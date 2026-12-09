package flow_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

type stepRowJSON struct {
	Attempts    int            `json:"attempts"`
	Timeout     string         `json:"timeout,omitempty"`
	Retry       *retryJSON     `json:"retry,omitempty"`
	OnExhausted map[string]any `json:"on_exhausted"`
}

type retryJSON struct {
	Temperature *float64 `json:"temperature,omitempty"`
	Seed        *int     `json:"seed,omitempty"`
}

type policyConfig struct {
	UnknownAttempts int
	MaterialSteps   map[string]stepRowJSON
	ReviewLock      string
	ReviewSteps     map[string]stepRowJSON
	PrepSteps       map[string]stepRowJSON
}

func mustPolicy(t *testing.T, cfg policyConfig) policy.Policy {
	t.Helper()
	if cfg.UnknownAttempts == 0 {
		cfg.UnknownAttempts = 2
	}
	materialFlow := map[string]any{
		"executors": map[string]any{"generate": "gen_main", "embed": "embed_main"},
	}
	if len(cfg.MaterialSteps) > 0 {
		materialFlow["steps"] = cfg.MaterialSteps
	}
	reviewFlow := map[string]any{
		"executors": map[string]any{"generate": "gen_main"},
	}
	if cfg.ReviewLock != "" {
		reviewFlow["lock"] = cfg.ReviewLock
	}
	if len(cfg.ReviewSteps) > 0 {
		reviewFlow["steps"] = cfg.ReviewSteps
	}
	prepFlow := map[string]any{
		"executors": map[string]any{"generate": "gen_main"},
	}
	if len(cfg.PrepSteps) > 0 {
		prepFlow["steps"] = cfg.PrepSteps
	}

	doc := map[string]any{
		"version":     1,
		"environment": "test",
		"calibrated_by": map[string]any{
			"executors.gen_main.output_cap_tokens": "test-run",
			"hosts.local.probe":                    "test-probe",
			"hosts.local.timeouts_to_service":      "test-d3",
		},
		"hosts": map[string]any{
			"local": map[string]any{
				"turn_wait_max":       nil,
				"warmup":              "gen_main",
				"timeouts_to_service": 4,
				"probe": map[string]any{
					"enabled":           true,
					"interval":          "5s",
					"timeout":           "3s",
					"failures_to_pause": 2,
				},
			},
		},
		"executors": map[string]any{
			"gen_main": map[string]any{
				"host":  "local",
				"class": "generate",
				"model": "gemma4:e4b",
				"output_cap_tokens": map[string]any{
					"review_answer":           256,
					"judge_pair":              256,
					"check_criterion":         256,
					"extract_ideas":           256,
					"score_relevance":         256,
					"digest_summary":          512,
					"digest_ideas":            768,
					"propose_multiple_choice": 1024,
					"propose_multiple_select": 1024,
					"propose_true_false":      1024,
					"propose_short_answer":    896,
					"propose_open_ended":      896,
					"verify_candidate":        256,
					"prepare_question":        nil,
					"generate_assessment":     nil,
				},
			},
			"embed_main": map[string]any{
				"host":  "local",
				"class": "embed",
				"model": "embeddinggemma",
			},
		},
		"unknown_cause": map[string]any{"attempts": cfg.UnknownAttempts},
		"flows": map[string]any{
			"material": materialFlow,
			"review":   reviewFlow,
			"prep":     prepFlow,
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal test policy: %v", err)
	}
	p, _, err := policy.Parse(raw)
	if err != nil {
		t.Fatalf("parse test policy: %v", err)
	}
	return p
}

type fakeClock struct {
	cur time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{cur: start}
}

func (c *fakeClock) Now() time.Time          { return c.cur }
func (c *fakeClock) Advance(d time.Duration) { c.cur = c.cur.Add(d) }

type fakeStep[In, Out any] struct {
	kind     flow.StepKind
	fn       func(ctx context.Context, in In, at flow.Attempt) flow.Result[Out]
	calls    int
	attempts []flow.Attempt
}

func newFakeStep[In, Out any](
	kind flow.StepKind,
	fn func(ctx context.Context, in In, at flow.Attempt) flow.Result[Out],
) *fakeStep[In, Out] {
	return &fakeStep[In, Out]{kind: kind, fn: fn}
}

func (s *fakeStep[In, Out]) Kind() flow.StepKind { return s.kind }

func (s *fakeStep[In, Out]) Run(ctx context.Context, in In, at flow.Attempt) flow.Result[Out] {
	s.calls++
	var cp flow.Attempt
	cp.N = at.N
	if at.Temperature != nil {
		v := *at.Temperature
		cp.Temperature = &v
	}
	if at.Seed != nil {
		v := *at.Seed
		cp.Seed = &v
	}
	s.attempts = append(s.attempts, cp)
	return s.fn(ctx, in, at)
}

func floatPtr(v float64) *float64 { return &v }
func intPtr(v int) *int           { return &v }

type funcTranslator func(ctx context.Context, err error) flow.Cause

func (f funcTranslator) Cause(ctx context.Context, err error) flow.Cause {
	return f(ctx, err)
}

func newTransitionEngine(t *testing.T, clk *fakeClock, obs flow.Observer) *flow.Engine {
	t.Helper()
	p := mustPolicy(t, policyConfig{
		UnknownAttempts: 2,
		MaterialSteps: map[string]stepRowJSON{
			"child_deg": {
				Attempts:    3,
				Timeout:     "30s",
				Retry:       &retryJSON{Temperature: floatPtr(0.3), Seed: intPtr(7919)},
				OnExhausted: map[string]any{"child": "degraded", "reason": "cdeg"},
			},
			"child_fail": {Attempts: 2, Timeout: "30s", OnExhausted: map[string]any{"child": "failed", "reason": "cfail"}},
			"child_wait": {Attempts: 2, Timeout: "30s", OnExhausted: map[string]any{"child": "waiting_person", "reason": "cwait"}},
			"item_deg":   {Attempts: 2, Timeout: "30s", OnExhausted: map[string]any{"item": "degraded", "reason": "ideg"}},
			"step_deg":   {Attempts: 2, Timeout: "30s", OnExhausted: map[string]any{"step": "degraded", "reason": "sdeg"}},
			"flow_fail":  {Attempts: 2, Timeout: "30s", OnExhausted: map[string]any{"flow": "failed", "reason": "ffail"}},
		},
	})
	var opts []flow.Option
	if clk != nil {
		opts = append(opts, flow.WithClock(clk.Now))
	}
	if obs != nil {
		opts = append(opts, flow.WithObserver(obs))
	}
	eng, err := flow.New(p, []flow.Spec{{
		Flow:    "material",
		Steps:   []flow.StepKind{"child_deg", "child_fail", "child_wait", "item_deg", "step_deg", "flow_fail"},
		Reasons: []flow.Reason{"partial_output", "manual_check"},
	}}, opts...)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	return eng
}

func assertSettled[T comparable](
	t *testing.T, got flow.Settled[T], calls int,
	wantEff flow.Effect, wantStep flow.StepKind, wantCause flow.Cause, wantReason flow.Reason,
	wantAttempts, wantCalls int,
) {
	t.Helper()
	if got.Effect != wantEff || got.Step != wantStep || got.Cause != wantCause || got.Reason != wantReason || got.Attempts != wantAttempts || calls != wantCalls {
		t.Fatalf("got (eff=%v step=%q cause=%q reason=%q attempts=%d calls=%d), want (eff=%v step=%q cause=%q reason=%q attempts=%d calls=%d)",
			got.Effect, got.Step, got.Cause, got.Reason, got.Attempts, calls,
			wantEff, wantStep, wantCause, wantReason, wantAttempts, wantCalls)
	}
}
