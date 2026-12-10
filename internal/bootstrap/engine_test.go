package bootstrap

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/flow/review"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

type testStep struct {
	kind flow.StepKind
	run  func(context.Context, struct{}, flow.Attempt) flow.Result[struct{}]
}

func (s testStep) Kind() flow.StepKind { return s.kind }
func (s testStep) Run(ctx context.Context, in struct{}, at flow.Attempt) flow.Result[struct{}] {
	return s.run(ctx, in, at)
}

func TestEngine_BuildsWithMaterialSpec(t *testing.T) {
	t.Parallel()

	log := &lineLogger{}
	defPol := policy.Default()
	eng, err := NewFlowEngine(defPol, FlowSpecs(), log)
	if err != nil {
		t.Fatalf("NewFlowEngine(default, FlowSpecs) unexpected error: %v", err)
	}
	// flows.review has steps since HU-WORKER.2: an engine with material alone no longer builds.
	if _, err := NewFlowEngine(defPol, []flow.Spec{material.Spec()}, log); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("an engine without the review spec must not build: %v", err)
	}
	fetchRow, ok := defPol.Row(string(material.Kind), string(material.StepFetchPDF))
	if !ok || fetchRow.Timeout != 120*time.Second {
		t.Fatalf("fetch_pdf timeout = %v (ok=%v), want 120s", fetchRow.Timeout, ok)
	}
	for _, step := range []flow.StepKind{
		material.StepDigestChunk,
		material.StepProposeMultipleChoice,
		material.StepProposeMultipleSelect,
		material.StepProposeTrueFalse,
		material.StepProposeShortAnswer,
		material.StepProposeOpenEnded,
		material.StepVerifyCandidate,
		material.StepJudgePair,
		material.StepScoreRelevance,
		material.StepEmbed,
	} {
		row, ok := defPol.Row(string(material.Kind), string(step))
		if !ok {
			t.Fatalf("missing default policy row for %q", step)
		}
		if row.Timeout != 0 {
			t.Errorf("model step %q timeout = %v, want 0 (client timeout governs inference, not wait)", step, row.Timeout)
		}
	}
	reasons := eng.Reasons()
	if len(reasons) == 0 {
		t.Fatal("expected non-empty closed Reasons() set")
	}
	for _, want := range []flow.Reason{
		flow.ReasonShutdown,
		flow.ReasonInvalidResult,
		flow.ReasonNoTimeLeft,
		"digest_chunk_service",
		"digest_exhausted_quality",
		material.ReasonNoSelected,
	} {
		if !slices.Contains(reasons, want) {
			t.Errorf("Reasons() missing %q", want)
		}
	}

	// Missing policy row for a declared material step.
	missingRowPolicy, _, err := policy.Parse([]byte(`{
  "version": 1,
  "environment": "test",
  "hosts": {
    "local": {
      "turn_wait_max": null,
      "warmup": null,
      "timeouts_to_service": null,
      "probe": { "enabled": false, "interval": "5s", "timeout": "3s", "failures_to_pause": 2 }
    }
  },
  "executors": {
    "gen_main": {
      "host": "local",
      "class": "generate",
      "model": "gemma4:e4b",
      "output_cap_tokens": {
        "review_answer": null, "judge_pair": null, "check_criterion": null,
        "extract_ideas": null, "score_relevance": null, "digest_summary": null, "digest_ideas": null,
        "propose_multiple_choice": null, "propose_multiple_select": null, "propose_true_false": null,
        "propose_short_answer": null, "propose_open_ended": null, "verify_candidate": null,
        "prepare_question": null, "generate_assessment": null
      }
    },
    "embed_main": { "host": "local", "class": "embed", "model": "embeddinggemma" }
  },
  "unknown_cause": { "attempts": 2 },
  "flows": {
    "material": {
      "executors": { "generate": "gen_main", "embed": "embed_main" },
      "steps": {
        "school_settings": { "attempts": 1, "on_exhausted": { "flow": "failed", "reason": "settings_rejected" } }
      }
    },
    "review": { "executors": { "generate": "gen_main" } },
    "prep": { "executors": { "generate": "gen_main" } }
  }
}`))
	if err != nil {
		t.Fatalf("policy.Parse: %v", err)
	}
	if _, err := NewFlowEngine(missingRowPolicy, []flow.Spec{material.Spec()}, log); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("expected ErrInvalidPolicy when material policy row is missing, got: %v", err)
	}

	// Undeclared step added to spec.
	undeclaredSpec := material.Spec()
	undeclaredSpec.Steps = append(append([]flow.StepKind(nil), undeclaredSpec.Steps...), "undeclared_step")
	if _, err := NewFlowEngine(policy.Default(), []flow.Spec{undeclaredSpec, review.Spec()}, log); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("expected ErrInvalidPolicy for undeclared step in spec, got: %v", err)
	}

	// Undeclared step added to policy (via overlay).
	dir := t.TempDir()
	writeOverlayFile(t, dir, "local", `{
  "version": 1,
  "environment": "local",
  "flows": {
    "material": {
      "steps": {
        "undeclared_policy_step": { "attempts": 1, "on_exhausted": { "flow": "failed", "reason": "undeclared_failed" } }
      }
    }
  }
}`)
	extraRowPolicy, _, err := policy.Load(policy.Request{Env: "local", Dirs: []string{dir}})
	if err != nil {
		t.Fatalf("policy.Load: %v", err)
	}
	if _, err := NewFlowEngine(extraRowPolicy, FlowSpecs(), log); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("expected ErrInvalidPolicy for undeclared step in policy, got: %v", err)
	}
}

func TestEngine_ObserverLogsTriesAndUnknownWarning(t *testing.T) {
	t.Parallel()

	log := &lineLogger{}
	eng, err := NewFlowEngine(policy.Default(), FlowSpecs(), log)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	calls := 0
	res := flow.Run(context.Background(), eng, material.Kind, testStep{
		kind: material.StepSchoolSettings,
		run: func(context.Context, struct{}, flow.Attempt) flow.Result[struct{}] {
			calls++
			return flow.Pass(struct{}{})
		},
	}, struct{}{})
	if res.Effect != flow.Proceed || calls != 1 {
		t.Fatalf("unexpected pass result: %+v calls=%d", res, calls)
	}

	dataErr := errors.New("invalid payload")
	res = flow.Run(context.Background(), eng, material.Kind, testStep{
		kind: material.StepSchoolSettings,
		run: func(context.Context, struct{}, flow.Attempt) flow.Result[struct{}] {
			return flow.Fail[struct{}](flow.CauseData, dataErr)
		},
	}, struct{}{})
	if res.Effect != flow.FailFlow {
		t.Fatalf("unexpected data fail result: %+v", res)
	}

	unknownErr := errors.New("boom")
	res = flow.Run(context.Background(), eng, material.Kind, testStep{
		kind: material.StepSchoolSettings,
		run: func(context.Context, struct{}, flow.Attempt) flow.Result[struct{}] {
			return flow.Fail[struct{}](flow.CauseUnknown, unknownErr)
		},
	}, struct{}{})
	if res.Effect != flow.FailFlow {
		t.Fatalf("unexpected fail result: %+v", res)
	}

	log.mu.Lock()
	lines := append([]loggedLine(nil), log.lines...)
	log.mu.Unlock()
	if len(lines) != 3 {
		t.Fatalf("expected 3 logged observer lines, got %d: %+v", len(lines), lines)
	}
	if lines[0].level != "debug" || lines[0].msg != "intento de paso" {
		t.Errorf("unexpected pass log line: %+v", lines[0])
	}
	if lines[1].level != "info" || lines[1].msg != "intento de paso" {
		t.Errorf("unexpected failed attempt log line: %+v", lines[1])
	}
	if lines[2].level != "warn" || lines[2].msg != flow.LogUnknownUncaught {
		t.Errorf("unexpected unknown log line: %+v", lines[2])
	}
}
