package main

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

const testNullOutputCapsJSON = `{"review_answer":null,"judge_pair":null,"check_criterion":null,` +
	`"extract_ideas":null,"score_relevance":null,"digest_summary":null,"digest_ideas":null,` +
	`"propose_multiple_choice":null,"propose_multiple_select":null,"propose_true_false":null,` +
	`"propose_short_answer":null,"propose_open_ended":null,"verify_candidate":null,` +
	`"prepare_question":null,"generate_assessment":null}`

func loadTestOverlayPolicy(t *testing.T, overlay string) (policy.Policy, policy.Source) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "policy-local.json")
	if err := os.WriteFile(path, []byte(overlay), 0o644); err != nil {
		t.Fatalf("write overlay: %v", err)
	}
	pol, src, err := loadHarnessPolicy("local", 120*time.Second, []string{dir})
	if err != nil {
		t.Fatalf("loadHarnessPolicy: %v", err)
	}
	return pol, src
}

func TestHarness_ExecutorByMode(t *testing.T) {
	overlay := `{
  "version": 1,
  "environment": "local",
  "executors": {
    "gen_review": {"host":"local","class":"generate","model":"qwen3:1.7b","output_cap_tokens":` + testNullOutputCapsJSON + `},
    "gen_prep":   {"host":"local","class":"generate","model":"qwen3:4b","output_cap_tokens":` + testNullOutputCapsJSON + `},
    "gen_fast":   {"host":"local","class":"generate","model":"gemma4:e2b","output_cap_tokens":` + testNullOutputCapsJSON + `}
  },
  "flows": {
    "review": {"executors": {"generate": "gen_review"}},
    "prep":   {"executors": {"generate": "gen_prep"}}
  }
}`
	pol, _ := loadTestOverlayPolicy(t, overlay)

	cases := []struct {
		mode     string
		wantFlow string
	}{
		{"bank", "review"},
		{"review", "review"},
		{"review-prep", "review"},
		{"prep", "prep"},
		{"generate", "material"},
		{"material", "material"},
		{"material-pairs", "material"},
		{"relevance", "material"},
	}
	for _, tc := range cases {
		t.Run("default_"+tc.mode, func(t *testing.T) {
			want, ok := pol.Assigned(tc.wantFlow, policy.ClassGenerate)
			if !ok {
				t.Fatalf("missing assigned generate executor for %s", tc.wantFlow)
			}
			got, err := resolveHarnessExecutor(pol, tc.mode, "")
			if err != nil {
				t.Fatalf("resolveHarnessExecutor(%s): %v", tc.mode, err)
			}
			if got.Name != want.Name || got.Model != want.Model {
				t.Fatalf("mode %s resolved %+v, want %+v", tc.mode, got, want)
			}
		})
	}

	t.Run("explicit_executor", func(t *testing.T) {
		got, err := resolveHarnessExecutor(pol, "bank", "gen_fast")
		if err != nil {
			t.Fatalf("resolveHarnessExecutor with -executor gen_fast: %v", err)
		}
		if got.Name != "gen_fast" || got.Model != "gemma4:e2b" {
			t.Fatalf("got %+v, want gen_fast (gemma4:e2b)", got)
		}
	})

	t.Run("unknown_executor_fails", func(t *testing.T) {
		if _, err := resolveHarnessExecutor(pol, "bank", "gen_missing"); err == nil {
			t.Fatal("expected error for unknown executor")
		}
	})

	t.Run("embed_executor_fails", func(t *testing.T) {
		if _, err := resolveHarnessExecutor(pol, "bank", "embed_main"); err == nil {
			t.Fatal("expected error when -executor names an embed executor")
		}
	})
}

func TestHarness_ModelOverrideIsRecorded(t *testing.T) {
	pol, src, err := loadHarnessPolicy("local", 120*time.Second, []string{"../../config"})
	if err != nil {
		t.Fatalf("loadHarnessPolicy: %v", err)
	}
	wantExec, _ := pol.Assigned("review", policy.ClassGenerate)

	t.Run("without_override", func(t *testing.T) {
		res, err := resolveHarnessExecutors(pol, "review", "", "", "", "http://localhost:11434", nil)
		if err != nil {
			t.Fatalf("resolveHarnessExecutors: %v", err)
		}
		if res.Model != wantExec.Model || res.ModelOverride {
			t.Fatalf("got model=%q override=%v, want %q false", res.Model, res.ModelOverride, wantExec.Model)
		}
		if res.Executor != wantExec.Name || res.Host != wantExec.Host {
			t.Fatalf("got executor=%q host=%q, want %q %q", res.Executor, res.Host, wantExec.Name, wantExec.Host)
		}
		info := newRunInfo("review", "local", res.Model, modelInfo{})
		info.Policy = &src
		info.Executor = res.Executor
		info.Host = res.Host
		info.ModelOverride = res.ModelOverride
		path, err := writeRun(t.TempDir(), info, map[string]any{})
		if err != nil {
			t.Fatalf("writeRun: %v", err)
		}
		raw, _ := os.ReadFile(path)
		var doc struct {
			Run map[string]any `json:"run"`
		}
		_ = json.Unmarshal(raw, &doc)
		if doc.Run["executor"] != wantExec.Name || doc.Run["host"] != wantExec.Host || doc.Run["model_override"] != false {
			t.Fatalf("unexpected run metadata: %v", doc.Run)
		}
	})

	t.Run("with_override_preserves_caps", func(t *testing.T) {
		res, err := resolveHarnessExecutors(pol, "review", "", "gemma4:e2b", "", "http://localhost:11434", nil)
		if err != nil {
			t.Fatalf("resolveHarnessExecutors: %v", err)
		}
		if res.Model != "gemma4:e2b" || !res.ModelOverride {
			t.Fatalf("got model=%q override=%v, want gemma4:e2b true", res.Model, res.ModelOverride)
		}
		if !maps.Equal(res.OutputCaps, wantExec.OutputCaps) {
			t.Fatalf("output caps changed on override: got=%v want=%v", res.OutputCaps, wantExec.OutputCaps)
		}

		var gotModel string
		var gotOpts map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Model   string         `json:"model"`
				Options map[string]any `json:"options"`
			}
			_ = json.Unmarshal(raw, &body)
			gotModel = body.Model
			gotOpts = body.Options
			_, _ = w.Write([]byte(`{"response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true,"done_reason":"stop"}`))
		}))
		defer srv.Close()

		p, err := buildProvider("local", providerFlags{
			ollamaURL:   srv.URL,
			ollamaModel: res.Model,
			timeout:     10 * time.Second,
			outputCaps:  res.OutputCaps,
			loaded:      res.GenLoaded,
		})
		if err != nil {
			t.Fatalf("buildProvider: %v", err)
		}
		if _, err := p.ReviewAnswer(context.Background(), llm.ReviewRequest{
			QuestionType: llm.QuestionTypeShortAnswer, QuestionText: "q", ExpectedAnswer: "e", StudentAnswer: "s",
		}); err != nil {
			t.Fatalf("ReviewAnswer: %v", err)
		}
		if gotModel != "gemma4:e2b" || gotOpts["num_predict"] != float64(256) {
			t.Fatalf("sent model=%q num_predict=%v, want gemma4:e2b and 256", gotModel, gotOpts["num_predict"])
		}

		info := newRunInfo("review", "local", res.Model, modelInfo{})
		info.Executor = res.Executor
		info.Host = res.Host
		info.ModelOverride = res.ModelOverride
		path, err := writeRun(t.TempDir(), info, map[string]any{})
		if err != nil {
			t.Fatalf("writeRun: %v", err)
		}
		raw, _ := os.ReadFile(path)
		var doc struct {
			Run map[string]any `json:"run"`
		}
		_ = json.Unmarshal(raw, &doc)
		if doc.Run["executor"] != wantExec.Name || doc.Run["host"] != wantExec.Host ||
			doc.Run["model"] != "gemma4:e2b" || doc.Run["model_override"] != true {
			t.Fatalf("unexpected run metadata: %v", doc.Run)
		}
	})
}

func TestHarness_RetiredEnvStops(t *testing.T) {
	for _, envVar := range []string{retiredEnvLocalModel, retiredEnvEmbedModel} {
		t.Setenv(envVar, "")
		if err := os.Unsetenv(envVar); err != nil {
			t.Fatalf("Unsetenv(%s): %v", envVar, err)
		}
	}
	if err := checkRetiredEnv(); err != nil {
		t.Fatalf("expected nil when retired vars unset, got %v", err)
	}
	for _, envVar := range []string{retiredEnvLocalModel, retiredEnvEmbedModel} {
		t.Run(envVar, func(t *testing.T) {
			t.Setenv(envVar, "gemma4:e2b")
			err := checkRetiredEnv()
			if err == nil {
				t.Fatalf("expected error when %s is set", envVar)
			}
			msg := err.Error()
			for _, want := range []string{"-executor", "-model", "-embed-model", "config/policy-<env>.json"} {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q missing hint %q", msg, want)
				}
			}
		})
	}
}

func TestHarness_HostFlagFeedsOtherHost(t *testing.T) {
	overlay := `{
  "version": 1,
  "environment": "local",
  "hosts": {
    "gpu": {"turn_wait_max":null,"warmup":null,"timeouts_to_service":null,"probe":{"enabled":false,"interval":"5s","timeout":"1s","failures_to_pause":2}}
  },
  "executors": {
    "embed_alt": {"host": "gpu", "class": "embed", "model": "nomic-embed-text"}
  },
  "flows": {
    "material": {"executors": {"embed": "embed_alt"}}
  }
}`
	twoHostPol, _ := loadTestOverlayPolicy(t, overlay)

	t.Run("missing_host_flag_fails", func(t *testing.T) {
		_, err := resolveHarnessExecutors(twoHostPol, "material", "", "", "", "http://localhost:11434", nil)
		if err == nil || !strings.Contains(err.Error(), "-host gpu=") {
			t.Fatalf("expected missing -host gpu= error, got %v", err)
		}
	})

	t.Run("distinct_hosts_distinct_loaded", func(t *testing.T) {
		hosts := make(hostURLFlag)
		if err := hosts.Set("gpu=http://10.0.0.2:11434"); err != nil {
			t.Fatalf("hosts.Set: %v", err)
		}
		res, err := resolveHarnessExecutors(twoHostPol, "material", "", "", "", "http://localhost:11434", hosts)
		if err != nil {
			t.Fatalf("resolveHarnessExecutors: %v", err)
		}
		if res.GenURL != "http://localhost:11434" || res.EmbedURL != "http://10.0.0.2:11434" {
			t.Fatalf("urls: gen=%q embed=%q", res.GenURL, res.EmbedURL)
		}
		if res.GenLoaded == nil || res.EmbedLoaded == nil || res.GenLoaded == res.EmbedLoaded {
			t.Fatalf("expected distinct non-nil LoadedModel instances across hosts: gen=%p embed=%p", res.GenLoaded, res.EmbedLoaded)
		}
		if urls := res.psURLs(); len(urls) != 2 || urls[0] != "http://localhost:11434" || urls[1] != "http://10.0.0.2:11434" {
			t.Fatalf("psURLs = %v", urls)
		}
	})

	t.Run("shared_host_shares_loaded", func(t *testing.T) {
		sameHostPol, _, err := loadHarnessPolicy("local", 120*time.Second, []string{"../../config"})
		if err != nil {
			t.Fatalf("loadHarnessPolicy: %v", err)
		}
		res, err := resolveHarnessExecutors(sameHostPol, "material", "", "", "", "http://localhost:11434", nil)
		if err != nil {
			t.Fatalf("resolveHarnessExecutors: %v", err)
		}
		if res.GenURL != "http://localhost:11434" || res.EmbedURL != "http://localhost:11434" {
			t.Fatalf("urls: gen=%q embed=%q", res.GenURL, res.EmbedURL)
		}
		if res.GenLoaded == nil || res.GenLoaded != res.EmbedLoaded {
			t.Fatalf("expected shared LoadedModel on same host: gen=%p embed=%p", res.GenLoaded, res.EmbedLoaded)
		}
		if urls := res.psURLs(); len(urls) != 1 || urls[0] != "http://localhost:11434" {
			t.Fatalf("psURLs = %v", urls)
		}
	})
}
