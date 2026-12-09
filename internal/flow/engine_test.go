package flow_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

func TestNew_Mismatch(t *testing.T) {
	basePolicy := mustPolicy(t, policyConfig{
		MaterialSteps: map[string]stepRowJSON{
			"digest": {
				Attempts:    2,
				Timeout:     "30s",
				OnExhausted: map[string]any{"child": "failed", "reason": "digest_exhausted"},
			},
			"propose": {
				Attempts:    2,
				Timeout:     "30s",
				OnExhausted: map[string]any{"step": "degraded", "reason": "no_candidates"},
			},
		},
	})

	cases := []struct {
		name   string
		policy policy.Policy
		specs  []flow.Spec
	}{
		{
			name:   "step_without_row",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:  "material",
				Steps: []flow.StepKind{"digest", "propose", "missing_row"},
			}},
		},
		{
			name:   "row_without_step_in_same_flow",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:  "material",
				Steps: []flow.StepKind{"digest"},
			}},
		},
		{
			name:   "row_in_unregistered_flow",
			policy: basePolicy,
			specs:  nil,
		},
		{
			name:   "unknown_flow_name",
			policy: basePolicy,
			specs: []flow.Spec{
				{Flow: "material", Steps: []flow.StepKind{"digest", "propose"}},
				{Flow: "unknown_flow"},
			},
		},
		{
			name:   "duplicate_flow_spec",
			policy: basePolicy,
			specs: []flow.Spec{
				{Flow: "material", Steps: []flow.StepKind{"digest", "propose"}},
				{Flow: "material", Steps: []flow.StepKind{"digest", "propose"}},
			},
		},
		{
			name:   "duplicate_step_in_spec",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:  "material",
				Steps: []flow.StepKind{"digest", "propose", "digest"},
			}},
		},
		{
			name:   "spec_reason_collides_with_reserved_engine",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:    "material",
				Steps:   []flow.StepKind{"digest", "propose"},
				Reasons: []flow.Reason{"shutdown"},
			}},
		},
		{
			name:   "spec_reason_collides_with_reserved_learning",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:    "material",
				Steps:   []flow.StepKind{"digest", "propose"},
				Reasons: []flow.Reason{"stale_no_heartbeat"},
			}},
		},
		{
			name:   "spec_reason_collides_with_exhausted_reason",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:    "material",
				Steps:   []flow.StepKind{"digest", "propose"},
				Reasons: []flow.Reason{"digest_exhausted_quality"},
			}},
		},
		{
			name:   "spec_reason_collides_with_step_service",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:    "material",
				Steps:   []flow.StepKind{"digest", "propose"},
				Reasons: []flow.Reason{"digest_service"},
			}},
		},
		{
			name:   "spec_reason_duplicated_in_same_spec",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:    "material",
				Steps:   []flow.StepKind{"digest", "propose"},
				Reasons: []flow.Reason{"custom_note", "custom_note"},
			}},
		},
		{
			name:   "spec_reason_collides_across_specs",
			policy: basePolicy,
			specs: []flow.Spec{
				{Flow: "material", Steps: []flow.StepKind{"digest", "propose"}, Reasons: []flow.Reason{"shared_reason"}},
				{Flow: "prep", Reasons: []flow.Reason{"shared_reason"}},
			},
		},
		{
			name:   "spec_reason_invalid_format",
			policy: basePolicy,
			specs: []flow.Spec{{
				Flow:    "material",
				Steps:   []flow.StepKind{"digest", "propose"},
				Reasons: []flow.Reason{"Bad-Reason"},
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := flow.New(tc.policy, tc.specs)
			if !errors.Is(err, policy.ErrInvalidPolicy) {
				t.Fatalf("New() err = %v, want errors.Is(_, policy.ErrInvalidPolicy)", err)
			}
		})
	}
}

func TestEngine_ReasonsIsClosed(t *testing.T) {
	p := mustPolicy(t, policyConfig{
		MaterialSteps: map[string]stepRowJSON{
			"digest": {
				Attempts:    2,
				Timeout:     "30s",
				OnExhausted: map[string]any{"child": "failed", "reason": "digest_exhausted"},
			},
			"shared_judge": {
				Attempts:    2,
				Timeout:     "30s",
				OnExhausted: map[string]any{"step": "degraded", "reason": "judge_exhausted"},
			},
		},
		PrepSteps: map[string]stepRowJSON{
			"shared_judge": {
				Attempts:    2,
				Timeout:     "30s",
				OnExhausted: map[string]any{"flow": "failed", "reason": "prep_exhausted"},
			},
		},
	})

	eng, err := flow.New(p, []flow.Spec{
		{
			Flow:    "material",
			Steps:   []flow.StepKind{"digest", "shared_judge"},
			Reasons: []flow.Reason{"partial_outline"},
		},
		{
			Flow:    "prep",
			Steps:   []flow.StepKind{"shared_judge"},
			Reasons: []flow.Reason{"needs_curated_bank"},
		},
	})
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}

	got := eng.Reasons()
	if !slices.IsSorted(got) {
		t.Fatalf("Reasons() is not sorted: %v", got)
	}
	seen := make(map[flow.Reason]bool, len(got))
	for _, r := range got {
		if !policy.ValidReason(string(r)) {
			t.Fatalf("invalid reason format in Reasons(): %q", r)
		}
		if seen[r] {
			t.Fatalf("duplicate reason in Reasons(): %q", r)
		}
		seen[r] = true
	}

	wantPresent := []flow.Reason{
		flow.ReasonShutdown,
		flow.ReasonInvalidResult,
		flow.ReasonNoTimeLeft,
		"stale_no_heartbeat",
		"never_taken",
		"resume_exhausted",
		"digest_service",
		"shared_judge_service",
		"digest_exhausted_quality",
		"digest_exhausted_time",
		"digest_exhausted_data",
		"digest_exhausted_unknown",
		"judge_exhausted_quality",
		"prep_exhausted_data",
		"partial_outline",
		"needs_curated_bank",
	}
	for _, w := range wantPresent {
		if !seen[w] {
			t.Fatalf("Reasons() missing %q; got %v", w, got)
		}
	}
}

func TestLogTexts_Stable(t *testing.T) {
	if flow.LogStepExhausted != "paso agotado" {
		t.Fatalf("LogStepExhausted = %q", flow.LogStepExhausted)
	}
	if flow.LogFlowParked != "flujo aparcado" {
		t.Fatalf("LogFlowParked = %q", flow.LogFlowParked)
	}
	if flow.LogUnknownUncaught != "causa desconocida sin traducir" {
		t.Fatalf("LogUnknownUncaught = %q", flow.LogUnknownUncaught)
	}
}
