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

	var gotOpts map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Options map[string]any `json:"options"`
		}
		_ = json.Unmarshal(raw, &body)
		gotOpts = body.Options
		_, _ = w.Write([]byte(`{"response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true,"done_reason":"stop"}`))
	}))
	defer srv.Close()

	cfg := &config.Config{}
	cfg.LLM.Local = config.LLMLocalConfig{BaseURL: srv.URL, Model: "gemma4:e4b", Timeout: 120 * time.Second}
	cfg.LLM.Embed = config.LLMEmbedConfig{BaseURL: srv.URL, Model: "embeddinggemma"}

	pol, src, err := LoadPolicy(cfg, "local", []string{dir})
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}

	log := &lineLogger{}
	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = log
	res, cleanup, err := b.
		WithPolicy(pol, src).
		WithLocalReadiness().
		WithLLMProvider().
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer func() { _ = cleanup() }()

	if res.LocalReadiness != nil {
		t.Errorf("expected nil LocalReadiness when probe.enabled=false")
	}

	line, ok := findLine(log, "✅ Política de inferencia cargada")
	if !ok {
		t.Fatal("missing startup policy log line")
	}
	fields := fieldMap(t, line.fields)
	if fields["policy_version"] != 1 || fields["policy_env"] != "local" || fields["policy_digest"] != src.Digest || fields["policy_file"] != src.File {
		t.Errorf("unexpected policy startup log fields: %v", fields)
	}

	if _, err := res.LLMProvider.ReviewAnswer(context.Background(), llm.ReviewRequest{
		QuestionType: llm.QuestionTypeShortAnswer, QuestionText: "q", ExpectedAnswer: "e", StudentAnswer: "s",
	}); err != nil {
		t.Fatalf("ReviewAnswer: %v", err)
	}
	if gotOpts["num_predict"] != float64(384) {
		t.Fatalf("num_predict = %v, want 384 from material generate executor", gotOpts["num_predict"])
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
	cfg.LLM.Local.Timeout = 120 * time.Second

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

func TestPolicy_SplitExecutorsStopUntilLanes(t *testing.T) {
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

	pol, src, err := policy.Load(policy.Request{Env: "local", Dirs: []string{dir}})
	if err != nil {
		t.Fatalf("policy.Load must allow distinct executors: %v", err)
	}

	cfg := &config.Config{}
	if _, _, err := LoadPolicy(cfg, "local", []string{dir}); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("LoadPolicy must stop when flows use distinct generate executors before AR-WORKER.5, got %v", err)
	}

	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = &lineLogger{}
	if _, _, err := b.WithPolicy(pol, src).Build(); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("WithPolicy must stop when flows use distinct generate executors before AR-WORKER.5, got %v", err)
	}
}
