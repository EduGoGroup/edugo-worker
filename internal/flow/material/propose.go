package material

import (
	"context"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

type missedPropose struct {
	cause  flow.Cause
	reason flow.Reason
}

// runPropose ejecuta las cinco llamadas de «preguntar» por tipo y la consolidación en Go.
func (f *Flow) runPropose(ctx context.Context, _ string, _ *m2m.NextChunk, artifacts materialpipeline.ChunkArtifactsV1) ([]materialpipeline.ConsolidatedCandidate, []missedPropose, *flow.ChildEnd) {
	types := llm.ProposeQuestionTypes()
	batches := make([]materialpipeline.ProposedBatch, 0, len(types))
	var missed []missedPropose

	for _, qt := range types {
		sk, _ := ProposeStepKind(qt)
		res := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[string, []materialpipeline.CandidatePayloadV1]{
			kind: sk,
			run: func(stepCtx context.Context, qType string, at flow.Attempt) flow.Result[[]materialpipeline.CandidatePayloadV1] {
				cands, err := f.cfg.Provider.ProposeQuestions(stepCtx, llm.ProposeQuestionsInput{
					Artifacts:    artifacts,
					QuestionType: qType,
					Language:     materialLanguage,
					Temperature:  at.Temperature,
				})
				return flow.FromError(stepCtx, f.cfg.GenerateCause, cands, err)
			},
		}, qt)
		switch res.Effect {
		case flow.Proceed:
			batches = append(batches, materialpipeline.ProposedBatch{RequestedType: qt, Candidates: res.Value})
		case flow.DegradeStep:
			missed = append(missed, missedPropose{cause: res.Cause, reason: res.Reason})
		default:
			if end, stopped := res.End(); stopped {
				return nil, nil, &end
			}
			end := flow.ChildEnd{State: flow.ChildFlowFailed, Step: res.Step, Cause: res.Cause, Reason: res.Reason}
			return nil, nil, &end
		}
	}

	consRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[[]materialpipeline.ProposedBatch, []materialpipeline.ConsolidatedCandidate]{
		kind: StepConsolidateCandidates,
		run: func(_ context.Context, b []materialpipeline.ProposedBatch, _ flow.Attempt) flow.Result[[]materialpipeline.ConsolidatedCandidate] {
			kept, discarded := materialpipeline.Consolidate(b)
			for _, d := range discarded {
				f.log().Warn("candidata descartada por el consolidador",
					"tipo_pedido", d.RequestedType, "idx", d.Index, "tipo", d.QuestionType, "motivo", d.Reason)
			}
			return flow.Pass(kept)
		},
	}, batches)
	if end, stopped := consRes.End(); stopped {
		return nil, nil, &end
	}

	return consRes.Value, missed, nil
}

func composeChunkEnd(missed []missedPropose, totalTypes, validCount int) flow.ChildEnd {
	if len(missed) == 0 {
		if validCount == 0 {
			return flow.ChildEnd{State: flow.ChildDegraded, Step: StepVerifyCandidate, Reason: ReasonNoValidCandidates}
		}
		return flow.ChildEnd{State: flow.ChildDone}
	}
	if validCount == 0 || (totalTypes > 0 && len(missed) == totalTypes) {
		return flow.ChildEnd{State: flow.ChildDegraded, Step: StepConsolidateCandidates, Reason: combineCauseReason("no_candidates", missed)}
	}
	if len(missed) == 1 {
		return flow.ChildEnd{State: flow.ChildDegraded, Step: StepConsolidateCandidates, Reason: missed[0].reason}
	}
	return flow.ChildEnd{State: flow.ChildDegraded, Step: StepConsolidateCandidates, Reason: combineCauseReason("types_missed", missed)}
}

func combineCauseReason(prefix string, missed []missedPropose) flow.Reason {
	first := missed[0].cause
	for _, m := range missed[1:] {
		if m.cause != first {
			return flow.Reason(prefix + "_mixed")
		}
	}
	return flow.Reason(prefix + "_" + string(first))
}
