package bootstrap

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	workermetrics "github.com/EduGoGroup/edugo-worker/internal/infrastructure/metrics"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	dto "github.com/prometheus/client_model/go"
)

var (
	sampleRevReq   = llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer, QuestionText: "q", ExpectedAnswer: "e", StudentAnswer: "s"}
	sampleJudgeReq = llm.PairEquivalenceRequest{QuestionText: "q", Expected: "a", Candidate: "b"}
)

func TestExecutors_DefaultPolicyAsksAsToday(t *testing.T) {
	raw, err := os.ReadFile("../llm/ollama/testdata/request_bytes.golden.json")
	var golden []struct{ Name, Body string }
	if err != nil || json.Unmarshal(raw, &golden) != nil {
		t.Fatalf("read/parse golden: %v", err)
	}
	const uOut = `{"version":1,"chunk_topic":"t","summary":"s","main_ideas":["a"],"secondary_ideas":[],"verdict":"correct","score":1,"feedback":"ok","ideas":["a"],"rationale":"r","candidates":[]}`
	var mu sync.Mutex
	var captured []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, string(raw))
		mu.Unlock()
		if r.URL.Path == "/api/embed" {
			_, _ = w.Write([]byte(`{"embeddings":[[0.1,0.2],[0.3,0.4]]}`))
			return
		}
		var req map[string]any
		if json.Unmarshal(raw, &req) == nil && req["prompt"] == "" {
			_, _ = w.Write([]byte(`{"model":"gemma4:e4b","response":"","done":true,"done_reason":"load"}`))
			return
		}
		out, _ := json.Marshal(map[string]any{"response": uOut, "done": true})
		_, _ = w.Write(out)
	}))
	defer srv.Close()

	b, _, log := buildExecTest(t, policy.Default(), policy.Source{Version: 1, Environment: "default"},
		map[string]config.LLMHostConfig{"local": {BaseURL: srv.URL, KeepAlive: 30 * time.Minute}}, nil)
	waitForCondition(t, "initial warmup", func() bool { return countLines(log, "modelo cargado") == 1 })
	replayGoldenCalls(t, b)

	mu.Lock()
	got := append([]string(nil), captured...)
	mu.Unlock()
	const loadBody = `{"model":"gemma4:e4b","prompt":"","stream":false,"keep_alive":"30m0s"}`
	if len(got) != 1+len(golden)+2 || got[0] != loadBody || got[1+len(golden)] != loadBody {
		t.Fatalf("unexpected sequence len=%d [0]=%s", len(got), got[0])
	}
	swap := func(s string) string {
		s = strings.ReplaceAll(strings.ReplaceAll(s, `"golden-model"`, `"gemma4:e4b"`), `"golden-embed"`, `"embeddinggemma"`)
		return strings.TrimSuffix(s, "}") + `,"keep_alive":"30m0s"}`
	}
	for i, g := range golden {
		if want := swap(g.Body); got[i+1] != want {
			t.Errorf("golden[%d] %s mismatch:\n got: %s\nwant: %s", i, g.Name, got[i+1], want)
		}
	}
	if want := swap(golden[5].Body); got[len(got)-1] != want {
		t.Errorf("post-embed judge_pair mismatch:\n got: %s\nwant: %s", got[len(got)-1], want)
	}
}

func TestExecutors_TwoModelsOneHostShareTurn(t *testing.T) {
	pol, src := loadOverlayPolicy(t, `{"version":1,"environment":"local","calibrated_by":{"executors.gen_mat.output_cap_tokens":"sin corrida"},"hosts":{"local":{"warmup":null,"probe":{"enabled":false}}},"executors":{"gen_mat":{"host":"local","class":"generate","model":"gemma4:e2b","output_cap_tokens":{"review_answer":null,"judge_pair":null,"check_criterion":null,"extract_ideas":null,"score_relevance":null,"digest_summary":null,"digest_ideas":null,"propose_multiple_choice":null,"propose_multiple_select":null,"propose_true_false":null,"propose_short_answer":null,"propose_open_ended":null,"verify_candidate":null,"prepare_question":null,"generate_assessment":null}}},"flows":{"material":{"executors":{"generate":"gen_mat"}}}}`)
	entered, release := make(chan struct{}), make(chan struct{})
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 1 {
			close(entered)
			<-release
		}
		_, _ = w.Write([]byte(`{"response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true,"done_reason":"stop"}`))
	}))
	defer srv.Close()

	b, _, _ := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: srv.URL, MaxInFlight: 1}}, nil)
	rev, _ := b.Lane("review")
	mat, _ := b.Lane("material")
	done1, done2 := make(chan error, 1), make(chan error, 1)
	go func() { _, err := rev.Generate.ReviewAnswer(context.Background(), sampleRevReq); done1 <- err }()
	<-entered
	go func() {
		_, err := mat.Generate.JudgePairEquivalence(context.Background(), sampleJudgeReq)
		done2 <- err
	}()
	time.Sleep(40 * time.Millisecond)
	if count.Load() != 1 {
		t.Fatalf("second model entered shared host turn early: count=%d", count.Load())
	}
	close(release)
	if err1, err2 := <-done1, <-done2; err1 != nil || err2 != nil {
		t.Fatalf("calls failed: err1=%v err2=%v", err1, err2)
	}
}

func TestExecutors_TwoHostsDoNotBlock(t *testing.T) {
	pol, src := loadOverlayPolicy(t, twoHostOverlay(false, 2, "", "", "gen_gpu", "gen_main"))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct{ Prompt string }
		if json.Unmarshal(raw, &req) == nil && req.Prompt == "" {
			_, _ = w.Write([]byte(`{"model":"gemma4:e4b","response":"","done":true,"done_reason":"load"}`))
			return
		}
		once.Do(func() { close(entered) })
		<-release
		_, _ = w.Write([]byte(`{"response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true,"done_reason":"stop"}`))
	}))
	defer localSrv.Close()
	gpuSrv := newSimpleOllamaServer(t, nil, nil)
	b, _, _ := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: localSrv.URL, MaxInFlight: 1}, "gpu": {BaseURL: gpuSrv.URL, MaxInFlight: 1}}, nil)
	rev, _ := b.Lane("review")
	mat, _ := b.Lane("material")
	done := make(chan error, 1)
	go func() { _, err := rev.Generate.ReviewAnswer(context.Background(), sampleRevReq); done <- err }()
	<-entered
	_, err := mat.Generate.JudgePairEquivalence(context.Background(), sampleJudgeReq)
	close(release)
	if err != nil || <-done != nil {
		t.Fatalf("host calls failed: gpu=%v", err)
	}
}

func TestExecutors_HoldThenCallDoesNotSelfBlock(t *testing.T) {
	pol, src := loadOverlayPolicy(t, `{"version":1,"environment":"local","hosts":{"local":{"warmup":null,"probe":{"enabled":false}}}}`)
	srv := newSimpleOllamaServer(t, nil, nil)
	b, _, _ := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: srv.URL, MaxInFlight: 1}}, nil)
	rev, _ := b.Lane("review")
	ctx, release, err := rev.Host.Turns.Hold(context.Background())
	if err != nil {
		t.Fatalf("Hold: %v", err)
	}
	defer release()
	if _, err := rev.Generate.ReviewAnswer(ctx, sampleRevReq); err != nil {
		t.Fatalf("ReviewAnswer inside Hold failed: %v", err)
	}
}

func TestExecutors_SameExecutorSharesInstance(t *testing.T) {
	srv := newSimpleOllamaServer(t, nil, nil)
	pol, src := loadOverlayPolicy(t, `{"version":1,"environment":"local","hosts":{"local":{"warmup":null,"probe":{"enabled":false}}}}`)
	b, _, _ := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: srv.URL}}, nil)
	mat, _ := b.Lane("material")
	rev, _ := b.Lane("review")
	prep, _ := b.Lane("prep")
	if mat.Generate != rev.Generate || rev.Generate != prep.Generate || mat.Host != rev.Host || rev.Host != prep.Host {
		t.Fatal("expected shared provider and host runtime pointers across flows")
	}
}

func TestExecutors_UnassignedIsNotBuilt(t *testing.T) {
	pol, src := loadOverlayPolicy(t, `{"version":1,"environment":"local","calibrated_by":{"executors.gen_unused.output_cap_tokens":"sin corrida"},"hosts":{"local":{"warmup":null,"probe":{"enabled":false}},"unused":{"turn_wait_max":null,"warmup":"gen_unused","timeouts_to_service":null,"probe":{"enabled":true,"interval":"5s","timeout":"1s","failures_to_pause":2}}},"executors":{"gen_unused":{"host":"unused","class":"generate","model":"gemma4:e2b","output_cap_tokens":{"review_answer":null,"judge_pair":null,"check_criterion":null,"extract_ideas":null,"score_relevance":null,"digest_summary":null,"digest_ideas":null,"propose_multiple_choice":null,"propose_multiple_select":null,"propose_true_false":null,"propose_short_answer":null,"propose_open_ended":null,"verify_candidate":null,"prepare_question":null,"generate_assessment":null}}}}`)
	localSrv := newSimpleOllamaServer(t, nil, nil)
	var unusedHits atomic.Int32
	unusedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { unusedHits.Add(1) }))
	defer unusedSrv.Close()
	_, res, _ := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: localSrv.URL}, "unused": {BaseURL: unusedSrv.URL}}, nil)
	time.Sleep(40 * time.Millisecond)
	if _, exists := res.Hosts["unused"]; exists || unusedHits.Load() != 0 {
		t.Fatalf("unassigned host must not be built or probed (hits=%d)", unusedHits.Load())
	}
}

func TestExecutors_WarmupPerHost(t *testing.T) {
	pol, src := loadOverlayPolicy(t, twoHostOverlay(false, 2, "gen_main", "gen_gpu", "gen_gpu", "gen_main"))
	var mu sync.Mutex
	var localModels, gpuModels []string
	rec := func(dst *[]string) func(string) {
		return func(body string) {
			var req struct{ Model string }
			_ = json.Unmarshal([]byte(body), &req)
			mu.Lock()
			*dst = append(*dst, req.Model)
			mu.Unlock()
		}
	}
	localSrv, gpuSrv := newSimpleOllamaServer(t, nil, rec(&localModels)), newSimpleOllamaServer(t, nil, rec(&gpuModels))
	_, _, log := buildExecTest(t, pol, src, map[string]config.LLMHostConfig{"local": {BaseURL: localSrv.URL}, "gpu": {BaseURL: gpuSrv.URL}}, nil)
	waitForCondition(t, "two warmups", func() bool { return countLines(log, "modelo cargado") == 2 })
	mu.Lock()
	defer mu.Unlock()
	if len(localModels) != 1 || localModels[0] != "gemma4:e4b" || len(gpuModels) != 1 || gpuModels[0] != "gemma4:e2b" {
		t.Fatalf("unexpected warmups local=%v gpu=%v", localModels, gpuModels)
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
