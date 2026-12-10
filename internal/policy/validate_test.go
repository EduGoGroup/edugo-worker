package policy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readDefaultMap(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("default.json")
	if err != nil {
		t.Fatalf("read default.json: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal default.json: %v", err)
	}
	return m
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func assertInvalidPolicyKey(t *testing.T, err error, wantKey string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", wantKey)
	}
	if !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("expected errors.Is(err, ErrInvalidPolicy), got: %v", err)
	}
	if !strings.Contains(err.Error(), wantKey) {
		t.Fatalf("expected error %q to mention %q", err.Error(), wantKey)
	}
}

func TestValidate_Rejects(t *testing.T) {
	fixtureCases := []struct {
		file    string
		wantKey string
		asEnv   string
	}{
		{file: "rule01_unknown_key.json", wantKey: "resume"},
		{file: "rule01_bad_version.json", wantKey: "version"},
		{file: "rule02_env_mismatch.json", wantKey: "environment", asEnv: "local"},
		{file: "rule03_bad_duration.json", wantKey: "hosts.local.probe.interval"},
		{file: "rule03_turn_wait_not_null.json", wantKey: "hosts.local.turn_wait_max"},
		{file: "rule04_gen_missing_kind.json", wantKey: "executors.gen_main.output_cap_tokens.verify_candidate"},
		{file: "rule04_embed_has_caps.json", wantKey: "executors.embed_main.output_cap_tokens"},
		{file: "rule05_missing_calibrated_by.json", wantKey: "executors.gen_main.output_cap_tokens"},
		{file: "rule06_probe_timeout_ge_interval.json", wantKey: "hosts.local.probe.timeout"},
		{file: "rule07_unknown_cause_zero.json", wantKey: "unknown_cause.attempts"},
		{file: "rule08_bad_on_exhausted.json", wantKey: "flows.material.steps.digest.on_exhausted"},
		{file: "rule09_reserved_reason.json", wantKey: "flows.material.steps.digest.on_exhausted.reason"},
		{file: "rule10_review_lock_exceeded.json", wantKey: "flows.review.lock"},
		{file: "rule12_bad_host.json", wantKey: "hosts.api"},
		{file: "rule13_executor_bad_host.json", wantKey: "executors.gen_main.host"},
		{file: "rule14_review_has_embed.json", wantKey: "flows.review.executors.embed"},
		{file: "rule15_timeouts_to_service_one.json", wantKey: "hosts.local.timeouts_to_service"},
	}

	for _, tc := range fixtureCases {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			if tc.asEnv != "" {
				dir := t.TempDir()
				dst := filepath.Join(dir, "policy-"+tc.asEnv+".json")
				if err := os.WriteFile(dst, raw, 0o600); err != nil {
					t.Fatalf("write temp env file: %v", err)
				}
				_, _, err = Load(Request{Env: tc.asEnv, Dirs: []string{dir}})
			} else {
				_, _, err = Parse(raw)
			}
			assertInvalidPolicyKey(t, err, tc.wantKey)
		})
	}

	mutationCases := []struct {
		name    string
		raw     []byte
		mutate  func(m map[string]any)
		wantKey string
	}{
		{name: "rule01_syntax", raw: []byte(`{"version": 1,`), wantKey: "invalid inference policy"},
		{name: "rule01_trailing", raw: []byte(`{"version":1}{}`), wantKey: "invalid inference policy"},
		{name: "rule01_non_object", raw: []byte(`[]`), wantKey: "invalid inference policy"},
		{name: "rule01_step_on_service", wantKey: "on_service", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["material"].(map[string]any)["steps"] = map[string]any{
				"digest": map[string]any{"attempts": 1, "on_service": "park", "on_exhausted": map[string]any{"child": "degraded", "reason": "r"}},
			}
		}},
		{name: "rule01_step_executor", wantKey: "executor", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["material"].(map[string]any)["steps"] = map[string]any{
				"digest": map[string]any{"attempts": 1, "executor": "gen_main", "on_exhausted": map[string]any{"child": "degraded", "reason": "r"}},
			}
		}},
		{name: "rule01_calibrated_non_string", wantKey: "calibrated_by.bad", mutate: func(m map[string]any) {
			m["calibrated_by"].(map[string]any)["bad"] = 123
		}},
		{name: "rule02_empty_env", wantKey: "environment", mutate: func(m map[string]any) {
			m["environment"] = ""
		}},
		{name: "rule03_lock_on_material", wantKey: "flows.material.lock", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["material"].(map[string]any)["lock"] = "10m"
		}},
		{name: "rule03_missing_turn_wait", wantKey: "hosts.local.turn_wait_max", mutate: func(m map[string]any) {
			delete(m["hosts"].(map[string]any)["local"].(map[string]any), "turn_wait_max")
		}},
		{name: "rule04_cap_zero", wantKey: "executors.gen_main.output_cap_tokens.review_answer", mutate: func(m map[string]any) {
			m["executors"].(map[string]any)["gen_main"].(map[string]any)["output_cap_tokens"].(map[string]any)["review_answer"] = 0
		}},
		{name: "rule04_cap_embed_key", wantKey: "executors.gen_main.output_cap_tokens.embed", mutate: func(m map[string]any) {
			m["executors"].(map[string]any)["gen_main"].(map[string]any)["output_cap_tokens"].(map[string]any)["embed"] = 256
		}},
		{name: "rule06_failures_zero", wantKey: "hosts.local.probe.failures_to_pause", mutate: func(m map[string]any) {
			m["hosts"].(map[string]any)["local"].(map[string]any)["probe"].(map[string]any)["failures_to_pause"] = 0
		}},
		{name: "rule08_unknown_flow", wantKey: "flows.other", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["other"] = map[string]any{"executors": map[string]any{"generate": "gen_main"}}
		}},
		{name: "rule08_temp_above_two", wantKey: "flows.material.steps.digest.retry.temperature", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["material"].(map[string]any)["steps"] = map[string]any{
				"digest": map[string]any{"attempts": 2, "retry": map[string]any{"temperature": 2.1}, "on_exhausted": map[string]any{"child": "degraded", "reason": "dig_fail"}},
			}
		}},
		{name: "rule08_seed_zero", wantKey: "flows.material.steps.digest.retry.seed", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["material"].(map[string]any)["steps"] = map[string]any{
				"digest": map[string]any{"attempts": 2, "retry": map[string]any{"seed": 0}, "on_exhausted": map[string]any{"child": "degraded", "reason": "dig_fail"}},
			}
		}},
		{name: "rule08_bad_target_state", wantKey: "flows.material.steps.digest.on_exhausted.flow", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["material"].(map[string]any)["steps"] = map[string]any{
				"digest": map[string]any{"attempts": 2, "on_exhausted": map[string]any{"flow": "degraded", "reason": "dig_fail"}},
			}
		}},
		{name: "rule09_bad_step_service_reason", wantKey: "flows.material.steps.BadStep", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["material"].(map[string]any)["steps"] = map[string]any{
				"BadStep": map[string]any{"attempts": 2, "on_exhausted": map[string]any{"child": "degraded", "reason": "dig_fail"}},
			}
		}},
		{name: "rule12_no_hosts", wantKey: "hosts", mutate: func(m map[string]any) {
			m["hosts"] = map[string]any{}
		}},
		{name: "rule12_warmup_empty_string", wantKey: "hosts.local.warmup", mutate: func(m map[string]any) {
			m["hosts"].(map[string]any)["local"].(map[string]any)["warmup"] = ""
		}},
		{name: "rule12_warmup_embed_exec", wantKey: "hosts.local.warmup", mutate: func(m map[string]any) {
			m["hosts"].(map[string]any)["local"].(map[string]any)["warmup"] = "embed_main"
		}},
		{name: "rule13_empty_model", wantKey: "executors.gen_main.model", mutate: func(m map[string]any) {
			m["executors"].(map[string]any)["gen_main"].(map[string]any)["model"] = "   "
		}},
		{name: "rule13_bad_class", wantKey: "executors.gen_main.class", mutate: func(m map[string]any) {
			m["executors"].(map[string]any)["gen_main"].(map[string]any)["class"] = "rerank"
		}},
		{name: "rule14_missing_material_embed", wantKey: "flows.material.executors.embed", mutate: func(m map[string]any) {
			delete(m["flows"].(map[string]any)["material"].(map[string]any)["executors"].(map[string]any), "embed")
		}},
		{name: "rule14_wrong_executor_class", wantKey: "flows.prep.executors.generate", mutate: func(m map[string]any) {
			m["flows"].(map[string]any)["prep"].(map[string]any)["executors"].(map[string]any)["generate"] = "embed_main"
		}},
		{name: "rule15_timeouts_float", wantKey: "hosts.local.timeouts_to_service", mutate: func(m map[string]any) {
			m["hosts"].(map[string]any)["local"].(map[string]any)["timeouts_to_service"] = 2.5
		}},
	}

	for _, tc := range mutationCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.raw
			if tc.mutate != nil {
				m := readDefaultMap(t)
				tc.mutate(m)
				raw = mustMarshal(t, m)
			}
			_, _, err := Parse(raw)
			assertInvalidPolicyKey(t, err, tc.wantKey)
		})
	}
}

func TestValidate_ReviewLock(t *testing.T) {
	t.Run("executors_only_needs_no_lock", func(t *testing.T) {
		m := readDefaultMap(t)
		if _, _, err := Parse(mustMarshal(t, m)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("two_by_120s_under_10m_passes", func(t *testing.T) {
		m := readDefaultMap(t)
		rev := m["flows"].(map[string]any)["review"].(map[string]any)
		rev["lock"] = "10m"
		rev["steps"] = map[string]any{
			"review_answer": map[string]any{
				"attempts":     2,
				"timeout":      "120s",
				"retry":        map[string]any{"temperature": 0.3, "seed": 7919},
				"on_exhausted": map[string]any{"child": "waiting_person", "reason": "review_exhausted"},
			},
		}
		p, _, err := Parse(mustMarshal(t, m))
		if err != nil {
			t.Fatalf("expected 2*120s < 10m to pass, got: %v", err)
		}
		row, ok := p.Row("review", "review_answer")
		if !ok || row.Attempts != 2 || row.Timeout != 120*time.Second || row.OnExhausted.Target != TargetChild || row.OnExhausted.State != "waiting_person" {
			t.Fatalf("unexpected step row: %+v (ok=%v)", row, ok)
		}
	})

	t.Run("five_by_120s_against_10m_fails", func(t *testing.T) {
		m := readDefaultMap(t)
		rev := m["flows"].(map[string]any)["review"].(map[string]any)
		rev["lock"] = "10m"
		rev["steps"] = map[string]any{
			"review_answer": map[string]any{
				"attempts":     5,
				"timeout":      "120s",
				"on_exhausted": map[string]any{"child": "waiting_person", "reason": "review_exhausted"},
			},
		}
		_, _, err := Parse(mustMarshal(t, m))
		assertInvalidPolicyKey(t, err, "flows.review.lock")
	})

	t.Run("steps_without_lock_or_timeout_fail", func(t *testing.T) {
		m := readDefaultMap(t)
		rev := m["flows"].(map[string]any)["review"].(map[string]any)
		delete(rev, "lock")
		rev["steps"] = map[string]any{
			"review_answer": map[string]any{
				"attempts":     2,
				"timeout":      "120s",
				"on_exhausted": map[string]any{"child": "waiting_person", "reason": "review_exhausted"},
			},
		}
		_, _, err := Parse(mustMarshal(t, m))
		assertInvalidPolicyKey(t, err, "flows.review.lock")

		rev["lock"] = "10m"
		delete(rev["steps"].(map[string]any)["review_answer"].(map[string]any), "timeout")
		_, _, err = Parse(mustMarshal(t, m))
		assertInvalidPolicyKey(t, err, "flows.review.steps.review_answer.timeout")
	})
}

func TestPolicy_Lock(t *testing.T) {
	p := Default()
	if lock, ok := p.Lock("review"); !ok || lock != 10*time.Minute {
		t.Fatalf("flows.review.lock = %s (%v), want 10m", lock, ok)
	}
	if _, ok := p.Lock("material"); ok {
		t.Fatal("only flows.review declares a lock")
	}
}

func TestValidate_UnassignedExecutorIsValid(t *testing.T) {
	m := readDefaultMap(t)
	m["calibrated_by"].(map[string]any)["executors.gen_spare.output_cap_tokens"] = "sin corrida"
	nullCaps := make(map[string]any)
	for k := range m["executors"].(map[string]any)["gen_main"].(map[string]any)["output_cap_tokens"].(map[string]any) {
		nullCaps[k] = nil
	}
	m["executors"].(map[string]any)["gen_spare"] = map[string]any{
		"host":              "local",
		"class":             "generate",
		"model":             "qwen3:8b",
		"output_cap_tokens": nullCaps,
	}
	p, _, err := Parse(mustMarshal(t, m))
	if err != nil {
		t.Fatalf("expected unassigned executor to be valid, got: %v", err)
	}
	ex, ok := p.Executor("gen_spare")
	if !ok || ex.Model != "qwen3:8b" || len(ex.OutputCaps) != 0 {
		t.Fatalf("unexpected gen_spare executor: %+v (ok=%v)", ex, ok)
	}
}
