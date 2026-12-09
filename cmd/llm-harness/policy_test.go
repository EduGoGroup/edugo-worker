package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/bootstrap"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

func TestHarness_SamePolicyAsWorker(t *testing.T) {
	dirs := []string{"../../config"}
	timeout := 120 * time.Second
	cfg := &config.Config{}
	cfg.LLM.Hosts = map[string]config.LLMHostConfig{"local": {BaseURL: "http://localhost:11434", Timeout: timeout}}

	for _, env := range []string{"local", "cloud"} {
		t.Run(env, func(t *testing.T) {
			wPol, wSrc, err := bootstrap.LoadPolicy(cfg, env, dirs)
			if err != nil {
				t.Fatalf("worker LoadPolicy(%s): %v", env, err)
			}
			hPol, hSrc, err := loadHarnessPolicy(env, timeout, dirs)
			if err != nil {
				t.Fatalf("harness loadHarnessPolicy(%s): %v", env, err)
			}
			if hSrc.Digest != wSrc.Digest || hSrc.Version != wSrc.Version || hSrc.Environment != wSrc.Environment {
				t.Fatalf("source mismatch for %s: harness=%+v worker=%+v", env, hSrc, wSrc)
			}
			wGen, _ := wPol.Assigned("material", policy.ClassGenerate)
			hGen, err := resolveHarnessExecutor(hPol, "material", "")
			if err != nil {
				t.Fatalf("resolveHarnessExecutor: %v", err)
			}
			if !maps.Equal(hGen.OutputCaps, wGen.OutputCaps) {
				t.Fatalf("output caps mismatch: harness=%v worker=%v", hGen.OutputCaps, wGen.OutputCaps)
			}
		})
	}

	t.Run("row timeout above flag ceiling fails", func(t *testing.T) {
		dir := t.TempDir()
		overlay := `{
  "version": 1,
  "environment": "local",
  "flows": {
    "material": {
      "steps": {
        "digest_chunk": {
          "attempts": 2,
          "timeout": "90s",
          "on_exhausted": { "child": "failed", "reason": "digest_exhausted" }
        }
      }
    }
  }
}`
		if err := os.WriteFile(filepath.Join(dir, "policy-local.json"), []byte(overlay), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadHarnessPolicy("local", 60*time.Second, []string{dir}); !errors.Is(err, policy.ErrInvalidPolicy) {
			t.Fatalf("expected ErrInvalidPolicy when step timeout 90s > -timeout 60s, got %v", err)
		}
	})
}

func TestHarness_RunInfoRecordsPolicy(t *testing.T) {
	pol, src, err := loadHarnessPolicy("local", 120*time.Second, []string{"../../config"})
	if err != nil {
		t.Fatalf("loadHarnessPolicy: %v", err)
	}
	genExec, err := resolveHarnessExecutor(pol, "material", "")
	if err != nil {
		t.Fatalf("resolveHarnessExecutor: %v", err)
	}
	caps := genExec.OutputCaps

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

	p, err := buildProvider("local", providerFlags{
		ollamaURL:   srv.URL,
		ollamaModel: "gemma4:e4b",
		timeout:     120 * time.Second,
		outputCaps:  caps,
	})
	if err != nil {
		t.Fatalf("buildProvider: %v", err)
	}
	if _, err := p.ReviewAnswer(context.Background(), llm.ReviewRequest{
		QuestionType: llm.QuestionTypeShortAnswer, QuestionText: "q", ExpectedAnswer: "e", StudentAnswer: "s",
	}); err != nil {
		t.Fatalf("ReviewAnswer: %v", err)
	}
	if gotOpts["num_predict"] != float64(256) {
		t.Fatalf("harness provider num_predict = %v, want 256", gotOpts["num_predict"])
	}

	info := newRunInfo("review", "local", "gemma4:e4b", modelInfo{})
	info.Policy = &src
	path, err := writeRun(t.TempDir(), info, map[string]any{"cases": 1})
	if err != nil {
		t.Fatalf("writeRun: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	var saved struct {
		Run struct {
			Policy *policy.Source `json:"policy"`
		} `json:"run"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("unmarshal run: %v", err)
	}
	if saved.Run.Policy == nil {
		t.Fatal("saved run JSON is missing run.policy")
	}
	if *saved.Run.Policy != src {
		t.Fatalf("saved run.policy = %+v, want %+v", *saved.Run.Policy, src)
	}
}
