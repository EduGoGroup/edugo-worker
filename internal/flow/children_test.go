package flow_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

func newChildrenEngine(t *testing.T) *flow.Engine {
	t.Helper()
	p := mustPolicy(t, policyConfig{
		MaterialSteps: map[string]stepRowJSON{
			"save_child": {
				Attempts:    1,
				Timeout:     "10s",
				OnExhausted: map[string]any{"flow": "failed", "reason": "save_failed"},
			},
		},
	})
	eng, err := flow.New(p, []flow.Spec{{
		Flow:  "material",
		Steps: []flow.StepKind{"save_child"},
	}})
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	return eng
}

func TestChildren_QualityIsolatesChild(t *testing.T) {
	eng := newChildrenEngine(t)
	var recorded []string
	rec := newFakeStep("save_child", func(_ context.Context, in flow.Ended[string], _ flow.Attempt) flow.Result[struct{}] {
		recorded = append(recorded, in.Child+":"+string(in.End.Reason))
		return flow.Pass(struct{}{})
	})

	kids := []string{"c1", "c2", "c3", "c4"}
	tally, stopped := flow.Children(context.Background(), eng, "material", kids, func(_ context.Context, c string) flow.ChildEnd {
		switch c {
		case "c2":
			return flow.ChildEnd{
				State:  flow.ChildDegraded,
				Step:   "propose",
				Cause:  flow.CauseQuality,
				Reason: "no_candidates_quality",
			}
		case "c3":
			return flow.ChildEnd{
				State:  flow.ChildFailed,
				Step:   "digest",
				Cause:  flow.CauseQuality,
				Reason: "digest_exhausted_quality",
			}
		default:
			return flow.ChildEnd{State: flow.ChildDone}
		}
	}, rec)

	if stopped != nil {
		t.Fatalf("stopped = %+v, want nil", stopped)
	}
	wantTally := flow.Tally{Done: 2, Degraded: 1, Failed: 1}
	if tally != wantTally {
		t.Fatalf("tally = %+v, want %+v", tally, wantTally)
	}
	if len(recorded) != 4 {
		t.Fatalf("recorded len = %d, want 4 (%v)", len(recorded), recorded)
	}
}

func TestChildren_ServiceStopsParent(t *testing.T) {
	eng := newChildrenEngine(t)
	var recorded []string
	var ran []string
	rec := newFakeStep("save_child", func(_ context.Context, in flow.Ended[string], _ flow.Attempt) flow.Result[struct{}] {
		recorded = append(recorded, in.Child)
		return flow.Pass(struct{}{})
	})

	kids := []string{"c1", "c2", "c3"}
	tally, stopped := flow.Children(context.Background(), eng, "material", kids, func(_ context.Context, c string) flow.ChildEnd {
		ran = append(ran, c)
		if c == "c2" {
			return flow.ChildEnd{
				State:  flow.ChildParked,
				Step:   "digest",
				Cause:  flow.CauseService,
				Reason: "digest_service",
			}
		}
		return flow.ChildEnd{State: flow.ChildDone}
	}, rec)

	if stopped == nil {
		t.Fatal("stopped = nil, want ChildParked")
	}
	if stopped.State != flow.ChildParked || stopped.Step != "digest" || stopped.Cause != flow.CauseService || stopped.Reason != "digest_service" {
		t.Fatalf("stopped = %+v, want parked digest_service", *stopped)
	}
	if tally != (flow.Tally{Done: 1}) {
		t.Fatalf("tally = %+v, want Done=1", tally)
	}
	if !slices.Equal(recorded, []string{"c1"}) {
		t.Fatalf("recorded = %v, want [c1] (parked child must not record)", recorded)
	}
	if !slices.Equal(ran, []string{"c1", "c2"}) {
		t.Fatalf("ran = %v, want [c1 c2]", ran)
	}
}

func TestChildren_RecordsBeforeNext(t *testing.T) {
	eng := newChildrenEngine(t)
	var order []string
	rec := newFakeStep("save_child", func(_ context.Context, in flow.Ended[string], _ flow.Attempt) flow.Result[struct{}] {
		order = append(order, "rec:"+in.Child)
		return flow.Pass(struct{}{})
	})

	kids := []string{"a", "b", "c"}
	tally, stopped := flow.Children(context.Background(), eng, "material", kids, func(_ context.Context, c string) flow.ChildEnd {
		order = append(order, "run:"+c)
		return flow.ChildEnd{State: flow.ChildDone}
	}, rec)

	if stopped != nil {
		t.Fatalf("stopped = %+v, want nil", stopped)
	}
	if tally != (flow.Tally{Done: 3}) {
		t.Fatalf("tally = %+v, want Done=3", tally)
	}
	wantOrder := []string{"run:a", "rec:a", "run:b", "rec:b", "run:c", "rec:c"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order = %v, want %v", order, wantOrder)
	}
}

func TestChildren_ParkWhileRecordingStops(t *testing.T) {
	eng := newChildrenEngine(t)
	var ran []string
	rec := newFakeStep("save_child", func(_ context.Context, in flow.Ended[string], _ flow.Attempt) flow.Result[struct{}] {
		if in.Child == "c2" {
			return flow.Retry[struct{}](flow.CauseService, errors.New("db down"))
		}
		return flow.Pass(struct{}{})
	})

	kids := []string{"c1", "c2", "c3"}
	tally, stopped := flow.Children(context.Background(), eng, "material", kids, func(_ context.Context, c string) flow.ChildEnd {
		ran = append(ran, c)
		return flow.ChildEnd{State: flow.ChildDone}
	}, rec)

	if stopped == nil {
		t.Fatal("stopped = nil, want parked while recording")
	}
	if stopped.State != flow.ChildParked || stopped.Step != "save_child" || stopped.Cause != flow.CauseService || stopped.Reason != "save_child_service" {
		t.Fatalf("stopped = %+v, want save_child_service parked", *stopped)
	}
	if tally != (flow.Tally{Done: 1}) {
		t.Fatalf("tally = %+v, want Done=1 (unrecorded c2 not counted)", tally)
	}
	if !slices.Equal(ran, []string{"c1", "c2"}) {
		t.Fatalf("ran = %v, want [c1 c2]", ran)
	}
}

func TestSettled_End(t *testing.T) {
	cont := []flow.Effect{flow.Proceed, flow.DegradeStep, flow.DegradeItem}
	for _, eff := range cont {
		if end, ok := (flow.Settled[int]{Effect: eff}).End(); ok || end != (flow.ChildEnd{}) {
			t.Fatalf("Effect %v: got (%+v, %v), want (zero, false)", eff, end, ok)
		}
	}

	terminal := []struct {
		eff  flow.Effect
		want flow.ChildState
	}{
		{flow.DegradeChild, flow.ChildDegraded},
		{flow.FailChild, flow.ChildFailed},
		{flow.FailFlow, flow.ChildFlowFailed},
		{flow.HandToPerson, flow.ChildWaiting},
		{flow.ParkFlow, flow.ChildParked},
	}
	for _, tc := range terminal {
		s := flow.Settled[int]{Effect: tc.eff, Step: "st", Cause: flow.CauseQuality, Reason: "r"}
		end, ok := s.End()
		if !ok || end.State != tc.want || end.Step != "st" || end.Cause != flow.CauseQuality || end.Reason != "r" {
			t.Fatalf("Effect %v: got (%+v, %v), want state %v", tc.eff, end, ok, tc.want)
		}
	}
}

func TestChildren_FlowFailedStopsParent(t *testing.T) {
	eng := newChildrenEngine(t)
	var recorded, ran []string
	rec := newFakeStep("save_child", func(_ context.Context, in flow.Ended[string], _ flow.Attempt) flow.Result[struct{}] {
		recorded = append(recorded, in.Child)
		return flow.Pass(struct{}{})
	})

	kids := []string{"c1", "c2", "c3"}
	tally, stopped := flow.Children(context.Background(), eng, "material", kids, func(_ context.Context, c string) flow.ChildEnd {
		ran = append(ran, c)
		if c == "c2" {
			return flow.ChildEnd{State: flow.ChildFlowFailed, Step: "digest", Reason: flow.ReasonInvalidResult}
		}
		return flow.ChildEnd{State: flow.ChildDone}
	}, rec)

	if stopped == nil || stopped.State != flow.ChildFlowFailed || stopped.Step != "digest" || stopped.Reason != flow.ReasonInvalidResult {
		t.Fatalf("stopped = %+v, want ChildFlowFailed digest/invalid_result", stopped)
	}
	if tally != (flow.Tally{Done: 1}) {
		t.Fatalf("tally = %+v, want Done=1", tally)
	}
	if !slices.Equal(recorded, []string{"c1"}) || !slices.Equal(ran, []string{"c1", "c2"}) {
		t.Fatalf("recorded=%v ran=%v, want [c1] and [c1 c2]", recorded, ran)
	}
}

func TestChildren_RecordNotSavedStops(t *testing.T) {
	cases := []struct {
		name        string
		onExhausted map[string]any
		wantReason  flow.Reason
	}{
		{"step_degraded", map[string]any{"step": "degraded", "reason": "save_degraded"}, "save_degraded_quality"},
		{"child_failed", map[string]any{"child": "failed", "reason": "save_failed"}, "save_failed_quality"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := mustPolicy(t, policyConfig{
				MaterialSteps: map[string]stepRowJSON{
					"save_child": {Attempts: 1, Timeout: "10s", OnExhausted: tc.onExhausted},
				},
			})
			eng, err := flow.New(p, []flow.Spec{{Flow: "material", Steps: []flow.StepKind{"save_child"}}})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			var ran []string
			rec := newFakeStep("save_child", func(_ context.Context, in flow.Ended[string], _ flow.Attempt) flow.Result[struct{}] {
				if in.Child == "c2" {
					return flow.Retry[struct{}](flow.CauseQuality, errors.New("not saved"))
				}
				return flow.Pass(struct{}{})
			})
			tally, stopped := flow.Children(context.Background(), eng, "material", []string{"c1", "c2", "c3"}, func(_ context.Context, c string) flow.ChildEnd {
				ran = append(ran, c)
				return flow.ChildEnd{State: flow.ChildDone}
			}, rec)
			if stopped == nil || stopped.State != flow.ChildFlowFailed || stopped.Step != "save_child" || stopped.Cause != flow.CauseQuality || stopped.Reason != tc.wantReason {
				t.Fatalf("stopped = %+v, want ChildFlowFailed save_child/%s", stopped, tc.wantReason)
			}
			if tally != (flow.Tally{Done: 1}) {
				t.Fatalf("tally = %+v, want Done=1", tally)
			}
			if !slices.Equal(ran, []string{"c1", "c2"}) {
				t.Fatalf("ran = %v, want [c1 c2]", ran)
			}
		})
	}
}
