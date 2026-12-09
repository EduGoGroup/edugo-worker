package flow_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

func TestRun_TransitionTable(t *testing.T) {
	boom := errors.New("boom")

	t.Run("passed_continues", func(t *testing.T) {
		eng := newTransitionEngine(t, nil, nil)
		st := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] {
			return flow.Pass("ok")
		})
		got := flow.Run(context.Background(), eng, "material", st, 1)
		assertSettled(t, got, st.calls, flow.Proceed, "child_deg", "", "", 1, 1)
		if got.Value != "ok" {
			t.Fatalf("Value = %q, want ok", got.Value)
		}
	})

	t.Run("degraded_continues", func(t *testing.T) {
		eng := newTransitionEngine(t, nil, nil)
		st := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] {
			return flow.Degrade(flow.Reason("partial_output"), "half")
		})
		got := flow.Run(context.Background(), eng, "material", st, 1)
		assertSettled(t, got, st.calls, flow.Proceed, "child_deg", "", "partial_output", 1, 1)
		if got.Value != "half" {
			t.Fatalf("Value = %q, want half", got.Value)
		}
	})

	t.Run("waiting_hands_to_person", func(t *testing.T) {
		eng := newTransitionEngine(t, nil, nil)
		st := newFakeStep("child_wait", func(context.Context, int, flow.Attempt) flow.Result[string] {
			return flow.Await[string]("manual_check")
		})
		got := flow.Run(context.Background(), eng, "material", st, 1)
		assertSettled(t, got, st.calls, flow.HandToPerson, "child_wait", "", "manual_check", 1, 1)
	})

	t.Run("retryable_repeats_with_knobs", func(t *testing.T) {
		eng := newTransitionEngine(t, nil, nil)
		st := newFakeStep("child_deg", func(_ context.Context, _ int, at flow.Attempt) flow.Result[string] {
			if at.N == 1 {
				return flow.Retry[string](flow.CauseTime, boom)
			}
			return flow.Pass("recovered")
		})
		got := flow.Run(context.Background(), eng, "material", st, 1)
		assertSettled(t, got, st.calls, flow.Proceed, "child_deg", "", "", 2, 2)
		if st.attempts[0].Temperature != nil || st.attempts[0].Seed != nil {
			t.Fatalf("try 1 knobs must be nil: %+v", st.attempts[0])
		}
		if st.attempts[1].Temperature == nil || *st.attempts[1].Temperature != 0.3 || st.attempts[1].Seed == nil || *st.attempts[1].Seed != 7919 {
			t.Fatalf("try 2 knobs mismatch: %+v", st.attempts[1])
		}
	})

	exhaustedCases := []struct {
		name   string
		step   flow.StepKind
		cause  flow.Cause
		want   flow.Effect
		reason flow.Reason
		tries  int
	}{
		{"exhausted_child_degraded", "child_deg", flow.CauseQuality, flow.DegradeChild, "cdeg_quality", 3},
		{"exhausted_child_failed", "child_fail", flow.CauseTime, flow.FailChild, "cfail_time", 2},
		{"exhausted_child_waiting_person", "child_wait", flow.CauseQuality, flow.HandToPerson, "cwait_quality", 2},
		{"exhausted_item_degraded", "item_deg", flow.CauseQuality, flow.DegradeItem, "ideg_quality", 2},
		{"exhausted_step_degraded", "step_deg", flow.CauseTime, flow.DegradeStep, "sdeg_time", 2},
		{"exhausted_flow_failed", "flow_fail", flow.CauseTime, flow.FailFlow, "ffail_time", 2},
	}
	for _, tc := range exhaustedCases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newTransitionEngine(t, nil, nil)
			st := newFakeStep(tc.step, func(context.Context, int, flow.Attempt) flow.Result[string] {
				return flow.Retry[string](tc.cause, boom)
			})
			got := flow.Run(context.Background(), eng, "material", st, 1)
			assertSettled(t, got, st.calls, tc.want, tc.step, tc.cause, tc.reason, tc.tries, tc.tries)
		})
	}

	t.Run("unknown_has_own_cap", func(t *testing.T) {
		eng := newTransitionEngine(t, nil, nil)
		st := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] {
			return flow.Retry[string](flow.CauseUnknown, boom)
		})
		got := flow.Run(context.Background(), eng, "material", st, 1)
		assertSettled(t, got, st.calls, flow.DegradeChild, "child_deg", flow.CauseUnknown, "cdeg_unknown", 2, 2)
	})

	fatalCases := []struct {
		name   string
		step   flow.StepKind
		want   flow.Effect
		reason flow.Reason
	}{
		{"data_fails_child", "child_deg", flow.FailChild, "cdeg_data"},
		{"data_fails_flow", "flow_fail", flow.FailFlow, "ffail_data"},
		{"data_degrades_item", "item_deg", flow.DegradeItem, "ideg_data"},
	}
	for _, tc := range fatalCases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newTransitionEngine(t, nil, nil)
			st := newFakeStep(tc.step, func(context.Context, int, flow.Attempt) flow.Result[string] {
				return flow.Fail[string](flow.CauseData, boom)
			})
			got := flow.Run(context.Background(), eng, "material", st, 1)
			assertSettled(t, got, st.calls, tc.want, tc.step, flow.CauseData, tc.reason, 1, 1)
		})
	}

	t.Run("service_parks", func(t *testing.T) {
		eng := newTransitionEngine(t, nil, nil)
		rStep := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] {
			return flow.Retry[string](flow.CauseService, boom)
		})
		assertSettled(t, flow.Run(context.Background(), eng, "material", rStep, 1), rStep.calls, flow.ParkFlow, "child_deg", flow.CauseService, "child_deg_service", 0, 1)

		fStep := newFakeStep("flow_fail", func(context.Context, int, flow.Attempt) flow.Result[string] {
			return flow.Fail[string](flow.CauseService, boom)
		})
		assertSettled(t, flow.Run(context.Background(), eng, "material", fStep, 1), fStep.calls, flow.ParkFlow, "flow_fail", flow.CauseService, "flow_fail_service", 0, 1)
	})

	t.Run("shutdown_parks", func(t *testing.T) {
		eng := newTransitionEngine(t, nil, nil)
		preCtx, preCancel := context.WithCancel(context.Background())
		preCancel()
		stPre := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] { return flow.Pass("never") })
		assertSettled(t, flow.Run(preCtx, eng, "material", stPre, 1), stPre.calls, flow.ParkFlow, "child_deg", flow.CauseService, flow.ReasonShutdown, 0, 0)

		midCtx, midCancel := context.WithCancel(context.Background())
		stMid := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] {
			midCancel()
			return flow.Retry[string](flow.CauseTime, context.Canceled)
		})
		assertSettled(t, flow.Run(midCtx, eng, "material", stMid, 1), stMid.calls, flow.ParkFlow, "child_deg", flow.CauseService, flow.ReasonShutdown, 0, 1)
	})

	t.Run("no_time_left_parks", func(t *testing.T) {
		t0 := time.Now().Add(time.Hour)
		clk := newFakeClock(t0)
		eng := newTransitionEngine(t, clk, nil)

		shortCtx, shortCancel := context.WithDeadline(context.Background(), t0.Add(15*time.Second))
		defer shortCancel()
		stPre := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] { return flow.Pass("never") })
		assertSettled(t, flow.Run(shortCtx, eng, "material", stPre, 1), stPre.calls, flow.ParkFlow, "child_deg", flow.CauseService, flow.ReasonNoTimeLeft, 0, 0)

		expCtx, expCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer expCancel()
		stExp := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] { return flow.Pass("never") })
		assertSettled(t, flow.Run(expCtx, eng, "material", stExp, 1), stExp.calls, flow.ParkFlow, "child_deg", flow.CauseService, flow.ReasonNoTimeLeft, 0, 0)

		midCtx, midCancel := context.WithDeadline(context.Background(), t0.Add(40*time.Second))
		defer midCancel()
		stMid := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] {
			clk.Advance(45 * time.Second)
			return flow.Retry[string](flow.CauseTime, context.DeadlineExceeded)
		})
		assertSettled(t, flow.Run(midCtx, eng, "material", stMid, 1), stMid.calls, flow.ParkFlow, "child_deg", flow.CauseService, flow.ReasonNoTimeLeft, 0, 1)
	})

	t.Run("malformed_fails_flow", func(t *testing.T) {
		eng := newTransitionEngine(t, nil, nil)
		bad := []flow.Result[string]{
			{},
			{Outcome: flow.Passed, Cause: flow.CauseQuality},
			{Outcome: flow.Retryable},
			{Outcome: flow.Fatal, Cause: "bogus"},
			{Outcome: flow.Degraded, Reason: "undeclared_reason"},
			{Outcome: flow.Degraded, Reason: "partial_output", Cause: flow.CauseQuality},
			{Outcome: flow.Waiting},
		}
		for i, res := range bad {
			st := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] { return res })
			got := flow.Run(context.Background(), eng, "material", st, 1)
			assertSettled(t, got, st.calls, flow.FailFlow, "child_deg", "", flow.ReasonInvalidResult, 0, 1)
			if !errors.Is(got.Err, flow.ErrInvalidResult) {
				t.Fatalf("case %d: Err = %v, want ErrInvalidResult", i, got.Err)
			}
		}
	})
}

func TestRun_LengthCutRetriesOnceByPolicy(t *testing.T) {
	newProposeEngine := func(attempts int) *flow.Engine {
		p := mustPolicy(t, policyConfig{
			MaterialSteps: map[string]stepRowJSON{
				"propose": {
					Attempts:    attempts,
					Timeout:     "120s",
					Retry:       &retryJSON{Temperature: floatPtr(0.3)},
					OnExhausted: map[string]any{"step": "degraded", "reason": "no_candidates"},
				},
			},
		})
		eng, err := flow.New(p, []flow.Spec{{Flow: "material", Steps: []flow.StepKind{"propose"}}})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng2 := newProposeEngine(2)
	recoverStep := newFakeStep("propose", func(_ context.Context, _ int, at flow.Attempt) flow.Result[string] {
		if at.N == 1 {
			return flow.Retry[string](flow.CauseQuality, errors.New("length cut"))
		}
		return flow.Pass("valid json")
	})
	assertSettled(t, flow.Run(context.Background(), eng2, "material", recoverStep, 1), recoverStep.calls, flow.Proceed, "propose", "", "", 2, 2)
	if recoverStep.attempts[0].Temperature != nil || recoverStep.attempts[1].Temperature == nil || *recoverStep.attempts[1].Temperature != 0.3 {
		t.Fatalf("attempts temperatures = (%v, %v), want (nil, 0.3)", recoverStep.attempts[0].Temperature, recoverStep.attempts[1].Temperature)
	}

	exhaustStep := newFakeStep("propose", func(context.Context, int, flow.Attempt) flow.Result[string] {
		return flow.Retry[string](flow.CauseQuality, errors.New("length cut"))
	})
	assertSettled(t, flow.Run(context.Background(), eng2, "material", exhaustStep, 1), exhaustStep.calls, flow.DegradeStep, "propose", flow.CauseQuality, "no_candidates_quality", 2, 2)

	eng1 := newProposeEngine(1)
	oneStep := newFakeStep("propose", func(context.Context, int, flow.Attempt) flow.Result[string] {
		return flow.Retry[string](flow.CauseQuality, errors.New("length cut"))
	})
	assertSettled(t, flow.Run(context.Background(), eng1, "material", oneStep, 1), oneStep.calls, flow.DegradeStep, "propose", flow.CauseQuality, "no_candidates_quality", 1, 1)
}

func TestRun_PerTryDeadlineFromRow(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(t0)
	eng := newTransitionEngine(t, clk, nil)

	var seenDL time.Time
	var hasDL bool
	st := newFakeStep("child_deg", func(ctx context.Context, _ int, _ flow.Attempt) flow.Result[string] {
		seenDL, hasDL = ctx.Deadline()
		return flow.Pass("ok")
	})
	flow.Run(context.Background(), eng, "material", st, 1)
	if !hasDL || !seenDL.Equal(t0.Add(30*time.Second)) {
		t.Fatalf("deadline = (%v, %v), want (%v, true)", seenDL, hasDL, t0.Add(30*time.Second))
	}
}

func TestRun_ObserverSeesEveryTry(t *testing.T) {
	var events []flow.TryEvent
	eng := newTransitionEngine(t, nil, func(ev flow.TryEvent) { events = append(events, ev) })
	st := newFakeStep("child_deg", func(_ context.Context, _ int, at flow.Attempt) flow.Result[string] {
		if at.N == 1 {
			return flow.Retry[string](flow.CauseQuality, errors.New("bad json"))
		}
		return flow.Pass("ok")
	})
	flow.Run(context.Background(), eng, "material", st, 1)
	if len(events) != 2 {
		t.Fatalf("observer got %d events, want 2: %+v", len(events), events)
	}
	if events[0].Flow != "material" || events[0].Step != "child_deg" || events[0].Try != 1 || events[0].Outcome != flow.Retryable || events[0].Cause != flow.CauseQuality {
		t.Fatalf("event[0] mismatch: %+v", events[0])
	}
	if events[1].Flow != "material" || events[1].Step != "child_deg" || events[1].Try != 2 || events[1].Outcome != flow.Passed || events[1].Cause != "" {
		t.Fatalf("event[1] mismatch: %+v", events[1])
	}

	events = nil
	badErr := errors.New("malformed")
	badStep := newFakeStep("child_deg", func(context.Context, int, flow.Attempt) flow.Result[string] {
		return flow.Result[string]{Outcome: flow.Degraded, Cause: flow.CauseQuality, Reason: "undeclared", Err: badErr}
	})
	got := flow.Run(context.Background(), eng, "material", badStep, 1)
	if got.Effect != flow.FailFlow || !errors.Is(got.Err, flow.ErrInvalidResult) {
		t.Fatalf("malformed Run = %+v, want FailFlow/ErrInvalidResult", got)
	}
	if len(events) != 1 || events[0].Try != 1 || events[0].Outcome != flow.Degraded || events[0].Cause != flow.CauseQuality || events[0].Reason != "undeclared" || !errors.Is(events[0].Err, badErr) {
		t.Fatalf("observer malformed event mismatch: %+v", events)
	}
}
