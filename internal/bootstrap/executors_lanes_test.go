package bootstrap

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	workermetrics "github.com/EduGoGroup/edugo-worker/internal/infrastructure/metrics"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	dto "github.com/prometheus/client_model/go"
)

func TestExecutors_WarmupPerHost(t *testing.T) {
	overlay := `{
  "version": 1,
  "environment": "local",
  "calibrated_by": {
    "executors.gen_gpu.output_cap_tokens": "sin corrida",
    "executors.gen_prep.output_cap_tokens": "sin corrida"
  },
  "hosts": {
    "local": {"warmup": "gen_main", "probe": {"enabled": false}},
    "gpu": {"turn_wait_max": null, "warmup": "gen_gpu", "timeouts_to_service": null, "probe": {"enabled": false, "interval": "5s", "timeout": "1s", "failures_to_pause": 2}},
    "cold": {"turn_wait_max": null, "warmup": null, "timeouts_to_service": null, "probe": {"enabled": false, "interval": "5s", "timeout": "1s", "failures_to_pause": 2}}
  },
  "executors": {
    "gen_gpu": {
      "host": "gpu",
      "class": "generate",
      "model": "gemma4:e2b",
      "output_cap_tokens": {"review_answer":null,"judge_pair":null,"check_criterion":null,"extract_ideas":null,"score_relevance":null,"digest_summary":null,"digest_ideas":null,"propose_multiple_choice":null,"propose_multiple_select":null,"propose_true_false":null,"propose_short_answer":null,"propose_open_ended":null,"verify_candidate":null,"prepare_question":null,"generate_assessment":null}
    },
    "gen_prep": {
      "host": "cold",
      "class": "generate",
      "model": "gemma4:e2b",
      "output_cap_tokens": {"review_answer":null,"judge_pair":null,"check_criterion":null,"extract_ideas":null,"score_relevance":null,"digest_summary":null,"digest_ideas":null,"propose_multiple_choice":null,"propose_multiple_select":null,"propose_true_false":null,"propose_short_answer":null,"propose_open_ended":null,"verify_candidate":null,"prepare_question":null,"generate_assessment":null}
    }
  },
  "flows": {
    "material": {"executors": {"generate": "gen_gpu"}},
    "review": {"executors": {"generate": "gen_main"}},
    "prep": {"executors": {"generate": "gen_prep"}}
  }
}`
	pol, src := loadOverlayPolicy(t, overlay)
	var mu sync.Mutex
	var localModels, gpuModels, coldModels []string
	rec := func(dst *[]string) func(string) {
		return func(body string) {
			var req struct{ Model string }
			_ = json.Unmarshal([]byte(body), &req)
			mu.Lock()
			*dst = append(*dst, req.Model)
			mu.Unlock()
		}
	}
	localSrv := newSimpleOllamaServer(t, nil, rec(&localModels))
	gpuSrv := newSimpleOllamaServer(t, nil, rec(&gpuModels))
	coldSrv := newSimpleOllamaServer(t, nil, rec(&coldModels))
	_, _, log := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{
		"local": {BaseURL: localSrv.URL},
		"gpu":   {BaseURL: gpuSrv.URL},
		"cold":  {BaseURL: coldSrv.URL},
	}, nil)
	waitForCondition(t, "two warmups", func() bool { return countLines(log, "modelo cargado") == 2 })
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(localModels) != 1 || localModels[0] != "gemma4:e4b" ||
		len(gpuModels) != 1 || gpuModels[0] != "gemma4:e2b" ||
		len(coldModels) != 0 {
		t.Fatalf("unexpected warmups local=%v gpu=%v cold=%v", localModels, gpuModels, coldModels)
	}
}

func TestExecutors_ReopenForgetsAndWarms(t *testing.T) {
	pol, src := loadOverlayPolicy(t, `{"version":1,"environment":"local","hosts":{"local":{"warmup":"gen_main","probe":{"enabled":true,"interval":"5s","timeout":"1s","failures_to_pause":2}}}}`)
	var down atomic.Bool
	var warmups atomic.Int32
	srv := newSimpleOllamaServer(t, &down, func(body string) {
		var req struct{ Prompt string }
		if json.Unmarshal([]byte(body), &req) == nil && req.Prompt == "" {
			warmups.Add(1)
		}
	})
	tk := newManualTicker()
	_, res, log := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: srv.URL}}, func(time.Duration) readiness.Ticker { return tk })
	waitForCondition(t, "initial warmup", func() bool { return countLines(log, "modelo cargado") == 1 && res.Hosts["local"].Gate.IsOpen() })
	down.Store(true)
	tk.tick()
	tk.tick()
	waitForCondition(t, "paused", func() bool { return !res.Hosts["local"].Gate.IsOpen() })
	down.Store(false)
	tk.tick()
	waitForCondition(t, "reopen warmup", func() bool { return res.Hosts["local"].Gate.IsOpen() && countLines(log, "modelo cargado") == 2 })
	if warmups.Load() != 2 {
		t.Fatalf("expected 2 warmups (startup + reopen), got %d", warmups.Load())
	}
}

func TestExecutors_DownHostDoesNotPauseOther(t *testing.T) {
	pol, src := loadOverlayPolicy(t, twoHostOverlay(true, 1, "", "", "gen_gpu", "gen_main"))
	var localDown atomic.Bool
	localDown.Store(true)
	localSrv, gpuSrv := newSimpleOllamaServer(t, &localDown, nil), newSimpleOllamaServer(t, nil, nil)
	b, res, _ := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: localSrv.URL}, "gpu": {BaseURL: gpuSrv.URL}}, nil)
	waitForCondition(t, "gpu open", res.Hosts["gpu"].Gate.IsOpen)
	if res.Hosts["local"].Gate.IsOpen() {
		t.Fatal("down host local should stay closed")
	}
	mat, _ := b.Lane("material")
	if _, err := mat.Generate.JudgePairEquivalence(context.Background(), sampleJudgeReq); err != nil {
		t.Fatalf("healthy gpu host call failed: %v", err)
	}
}

func TestExecutors_SweepSkipsOnAnyClosedGate(t *testing.T) {
	pol, src := loadOverlayPolicy(t, twoHostOverlay(true, 1, "", "", "gen_gpu", "gen_main"))
	var gpuDown atomic.Bool
	gpuDown.Store(true)
	localSrv, gpuSrv := newSimpleOllamaServer(t, nil, nil), newSimpleOllamaServer(t, &gpuDown, nil)
	pool := &tickerPool{}
	_, res, _ := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: localSrv.URL}, "gpu": {BaseURL: gpuSrv.URL}}, pool.next)
	waitForCondition(t, "local open", res.Hosts["local"].Gate.IsOpen)
	if !res.AnyAssignedHostPaused() {
		t.Fatal("expected AnyAssignedHostPaused() == true while gpu gate is closed")
	}
	gpuDown.Store(false)
	pool.tickAll()
	waitForCondition(t, "gpu open", res.Hosts["gpu"].Gate.IsOpen)
	if res.AnyAssignedHostPaused() {
		t.Fatal("expected AnyAssignedHostPaused() == false when all assigned gates open")
	}
}

func TestExecutors_PausedMetricHasHost(t *testing.T) {
	pol, src := loadOverlayPolicy(t, twoHostOverlay(true, 1, "", "", "gen_gpu", "gen_main"))
	var localDown atomic.Bool
	localDown.Store(true)
	localSrv, gpuSrv := newSimpleOllamaServer(t, &localDown, nil), newSimpleOllamaServer(t, nil, nil)
	pool := &tickerPool{}
	_, res, log := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: localSrv.URL}, "gpu": {BaseURL: gpuSrv.URL}}, pool.next)
	waitForCondition(t, "gpu open and local paused", func() bool {
		return res.Hosts["gpu"].Gate.IsOpen() && hasLineWithField(log, "inferencia local pausada: Ollama no responde", "failures", 1)
	})
	gaugeVal := func(host string) float64 {
		m := &dto.Metric{}
		_ = workermetrics.LocalInferencePaused.WithLabelValues(host).Write(m)
		return m.GetGauge().GetValue()
	}
	if gaugeVal("local") != 1 || gaugeVal("gpu") != 0 {
		t.Errorf("unexpected paused metrics local=%v gpu=%v", gaugeVal("local"), gaugeVal("gpu"))
	}
	localDown.Store(false)
	pool.tickAll()
	waitForCondition(t, "local resumed", res.Hosts["local"].Gate.IsOpen)
	if gaugeVal("local") != 0 {
		t.Errorf("local resumed metric = %v, want 0", gaugeVal("local"))
	}
}
