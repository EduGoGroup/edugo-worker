package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

func writeOverlayFile(t *testing.T, dir, env, body string) string {
	t.Helper()
	p := filepath.Join(dir, "policy-"+env+".json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestWithPolicy_ProviderSendsCaps(t *testing.T) {
	dir := t.TempDir()
	writeOverlayFile(t, dir, "local", `{
  "version": 1,
  "environment": "local",
  "hosts": {
    "local": {
      "probe": { "enabled": false }
    }
  },
  "executors": {
    "gen_main": {
      "output_cap_tokens": {
        "review_answer": 384
      }
    }
  }
}`)

	var (
		mu      sync.Mutex
		gotOpts map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Prompt  string         `json:"prompt"`
			Options map[string]any `json:"options"`
		}
		_ = json.Unmarshal(raw, &body)
		if body.Prompt == "" {
			_, _ = w.Write([]byte(`{"response":"","done":true,"done_reason":"load"}`))
			return
		}
		mu.Lock()
		gotOpts = body.Options
		mu.Unlock()
		_, _ = w.Write([]byte(`{"response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true,"done_reason":"stop"}`))
	}))
	defer srv.Close()

	cfg := &config.Config{}
	cfg.LLM.Hosts = map[string]config.LLMHostConfig{
		"local": {BaseURL: srv.URL, Timeout: 120 * time.Second},
	}

	pol, src, err := LoadPolicy(cfg, "local", []string{dir})
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}

	log := &lineLogger{}
	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = log
	res, cleanup, err := b.
		WithPolicy(pol, src).
		WithExecutors().
		WithLLMProvider().
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer func() { _ = cleanup() }()

	if res.Hosts["local"] == nil {
		t.Fatalf("expected Hosts[local] runtime")
	}
	if res.Hosts["local"].Gate != nil {
		t.Errorf("expected nil Gate on Hosts[local] when probe.enabled=false")
	}

	line, ok := findLine(log, "✅ Política de inferencia cargada")
	if !ok {
		t.Fatal("missing startup policy log line")
	}
	fields := fieldMap(t, line.fields)
	if fields["policy_version"] != 1 || fields["policy_env"] != "local" || fields["policy_digest"] != src.Digest || fields["policy_file"] != src.File {
		t.Errorf("unexpected policy startup log fields: %v", fields)
	}

	lane, err := b.Lane("material")
	if err != nil {
		t.Fatalf("Lane(material): %v", err)
	}
	if _, err := lane.Generate.ReviewAnswer(context.Background(), llm.ReviewRequest{
		QuestionType: llm.QuestionTypeShortAnswer, QuestionText: "q", ExpectedAnswer: "e", StudentAnswer: "s",
	}); err != nil {
		t.Fatalf("ReviewAnswer: %v", err)
	}
	mu.Lock()
	numPredict := gotOpts["num_predict"]
	mu.Unlock()
	if numPredict != float64(384) {
		t.Fatalf("num_predict = %v, want 384 from material generate executor", numPredict)
	}
}

func TestLoadPolicy_InvalidStops(t *testing.T) {
	dir := t.TempDir()
	writeOverlayFile(t, dir, "local", `{"version": 2, "environment": "local"}`)

	cfg := &config.Config{}
	if _, _, err := LoadPolicy(cfg, "local", []string{dir}); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("expected ErrInvalidPolicy from LoadPolicy, got %v", err)
	}

	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = &lineLogger{}
	if _, _, err := b.WithPolicy(policy.Policy{}, policy.Source{}).Build(); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("expected ErrInvalidPolicy from WithPolicy on zero Policy, got %v", err)
	}
}

func TestCeilings_RowAboveClient(t *testing.T) {
	cfg := &config.Config{}
	cfg.LLM.Hosts = map[string]config.LLMHostConfig{
		"local": {Timeout: 120 * time.Second},
	}

	t.Run("above ceiling fails", func(t *testing.T) {
		dir := t.TempDir()
		writeOverlayFile(t, dir, "local", `{
  "version": 1,
  "environment": "local",
  "flows": {
    "material": {
      "steps": {
        "digest_chunk": {
          "attempts": 2,
          "timeout": "180s",
          "on_exhausted": { "child": "failed", "reason": "digest_exhausted" }
        }
      }
    }
  }
}`)
		if _, _, err := LoadPolicy(cfg, "local", []string{dir}); !errors.Is(err, policy.ErrInvalidPolicy) {
			t.Fatalf("expected ErrInvalidPolicy when row timeout 180s > client 120s, got %v", err)
		}
		pol, src, err := policy.Load(policy.Request{Env: "local", Dirs: []string{dir}})
		if err != nil {
			t.Fatalf("policy.Load alone must succeed: %v", err)
		}
		b := NewResourceBuilder(context.Background(), cfg)
		b.logger = &lineLogger{}
		if _, _, err := b.WithPolicy(pol, src).Build(); !errors.Is(err, policy.ErrInvalidPolicy) {
			t.Fatalf("expected WithPolicy to reject row timeout > client timeout, got %v", err)
		}
	})

	t.Run("equal to ceiling passes", func(t *testing.T) {
		dir := t.TempDir()
		writeOverlayFile(t, dir, "local", `{
  "version": 1,
  "environment": "local",
  "flows": {
    "material": {
      "steps": {
        "digest_chunk": {
          "attempts": 2,
          "timeout": "120s",
          "on_exhausted": { "child": "failed", "reason": "digest_exhausted" }
        }
      }
    }
  }
}`)
		if _, _, err := LoadPolicy(cfg, "local", []string{dir}); err != nil {
			t.Fatalf("row timeout equal to client ceiling must pass, got %v", err)
		}
	})
}

func TestPolicy_SplitExecutorsAllowed(t *testing.T) {
	dir := t.TempDir()
	writeOverlayFile(t, dir, "local", `{
  "version": 1,
  "environment": "local",
  "calibrated_by": { "executors.gen_pdf.output_cap_tokens": "sin corrida" },
  "executors": {
    "gen_pdf": {
      "host": "local",
      "class": "generate",
      "model": "gemma4:e2b",
      "output_cap_tokens": {
        "review_answer": null, "judge_pair": null, "check_criterion": null,
        "extract_ideas": null, "score_relevance": null, "digest_summary": null, "digest_ideas": null,
        "propose_multiple_choice": null, "propose_multiple_select": null, "propose_true_false": null,
        "propose_short_answer": null, "propose_open_ended": null, "verify_candidate": null,
        "prepare_question": null, "generate_assessment": null
      }
    }
  },
  "flows": {
    "material": { "executors": { "generate": "gen_pdf" } }
  }
}`)

	cfg := &config.Config{}
	pol, src, err := LoadPolicy(cfg, "local", []string{dir})
	if err != nil {
		t.Fatalf("LoadPolicy must allow distinct generate executors: %v", err)
	}

	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = &lineLogger{}
	_, cleanup, err := b.WithPolicy(pol, src).Build()
	if err != nil {
		t.Fatalf("WithPolicy must allow distinct generate executors: %v", err)
	}
	_ = cleanup()
}

func TestPolicyHosts_MissingInConfigStops(t *testing.T) {
	dir := t.TempDir()
	writeOverlayFile(t, dir, "local", `{
  "version": 1,
  "environment": "local",
  "hosts": {
    "gpu": {
      "turn_wait_max": null,
      "warmup": null,
      "timeouts_to_service": null,
      "probe": { "enabled": false, "interval": "5s", "timeout": "3s", "failures_to_pause": 2 }
    }
  },
  "calibrated_by": { "executors.gen_gpu.output_cap_tokens": "sin corrida" },
  "executors": {
    "gen_gpu": {
      "host": "gpu",
      "class": "generate",
      "model": "gemma4:e2b",
      "output_cap_tokens": {
        "review_answer": null, "judge_pair": null, "check_criterion": null,
        "extract_ideas": null, "score_relevance": null, "digest_summary": null, "digest_ideas": null,
        "propose_multiple_choice": null, "propose_multiple_select": null, "propose_true_false": null,
        "propose_short_answer": null, "propose_open_ended": null, "verify_candidate": null,
        "prepare_question": null, "generate_assessment": null
      }
    }
  },
  "flows": {
    "material": { "executors": { "generate": "gen_gpu" } }
  }
}`)

	cfg := &config.Config{}
	cfg.LLM.Hosts = map[string]config.LLMHostConfig{
		"local": {BaseURL: "http://localhost:11434"},
	}

	_, _, err := LoadPolicy(cfg, "local", []string{dir})
	if !errors.Is(err, policy.ErrInvalidPolicy) || !strings.Contains(err.Error(), "gpu") {
		t.Fatalf("expected ErrInvalidPolicy naming missing host gpu, got %v", err)
	}

	pol, src, err := policy.Load(policy.Request{Env: "local", Dirs: []string{dir}})
	if err != nil {
		t.Fatalf("policy.Load alone must succeed: %v", err)
	}
	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = &lineLogger{}
	if _, _, err := b.WithPolicy(pol, src).Build(); !errors.Is(err, policy.ErrInvalidPolicy) || !strings.Contains(err.Error(), "gpu") {
		t.Fatalf("expected WithPolicy to reject missing host gpu, got %v", err)
	}
}

func TestCeilings_PerHost(t *testing.T) {
	cfg := &config.Config{}
	cfg.LLM.Hosts = map[string]config.LLMHostConfig{
		"local": {BaseURL: "http://localhost:11434", Timeout: 30 * time.Second},
		"gpu":   {BaseURL: "http://gpu:11434", Timeout: 180 * time.Second},
	}

	baseHostExec := `{
  "version": 1,
  "environment": "local",
  "hosts": {
    "gpu": {
      "turn_wait_max": null,
      "warmup": null,
      "timeouts_to_service": null,
      "probe": { "enabled": false, "interval": "5s", "timeout": "3s", "failures_to_pause": 2 }
    }
  },
  "calibrated_by": { "executors.gen_gpu.output_cap_tokens": "sin corrida" },
  "executors": {
    "gen_gpu": {
      "host": "gpu",
      "class": "generate",
      "model": "gemma4:e2b",
      "output_cap_tokens": {
        "review_answer": null, "judge_pair": null, "check_criterion": null,
        "extract_ideas": null, "score_relevance": null, "digest_summary": null, "digest_ideas": null,
        "propose_multiple_choice": null, "propose_multiple_select": null, "propose_true_false": null,
        "propose_short_answer": null, "propose_open_ended": null, "verify_candidate": null,
        "prepare_question": null, "generate_assessment": null
      }
    }
  },
  "flows": {
    "material": {
      "executors": { "generate": "gen_gpu" },
      "steps": {
        "digest_chunk": {
          "attempts": 2,
          "timeout": "150s",
          "on_exhausted": { "child": "failed", "reason": "digest_exhausted" }
        }
      }
    },
    "review": {
      "lock": "120s",
      "steps": {
        "review_answer": {
          "attempts": 2,
          "timeout": "%s",
          "on_exhausted": { "item": "degraded", "reason": "review_exhausted" }
        }
      }
    }
  }
}`

	t.Run("each flow checked against its own host timeout", func(t *testing.T) {
		dir := t.TempDir()
		writeOverlayFile(t, dir, "local", strings.Replace(baseHostExec, `"%s"`, `"25s"`, 1))
		if _, _, err := LoadPolicy(cfg, "local", []string{dir}); err != nil {
			t.Fatalf("material 150s <= gpu 180s and review 25s <= local 30s must pass, got %v", err)
		}
	})

	t.Run("review above local timeout fails even if below gpu timeout", func(t *testing.T) {
		dir := t.TempDir()
		writeOverlayFile(t, dir, "local", strings.Replace(baseHostExec, `"%s"`, `"45s"`, 1))
		_, _, err := LoadPolicy(cfg, "local", []string{dir})
		if !errors.Is(err, policy.ErrInvalidPolicy) || !strings.Contains(err.Error(), "flows.review.steps.review_answer.timeout") {
			t.Fatalf("expected ErrInvalidPolicy for review timeout > local 30s, got %v", err)
		}
	})
}
