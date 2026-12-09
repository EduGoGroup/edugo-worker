package material

import (
	"context"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// runVerify verifies each consolidated candidate against the chunk ideas.
func (f *Flow) runVerify(ctx context.Context, _ string, _ *m2m.NextChunk, artifacts materialpipeline.ChunkArtifactsV1, cands []materialpipeline.ConsolidatedCandidate) ([]m2m.CandidatePayload, int, *flow.ChildEnd) {
	if len(cands) == 0 {
		return nil, 0, nil
	}
	ideas := append(append([]string{}, artifacts.MainIdeas...), artifacts.SecondaryIdeas...)
	out := make([]m2m.CandidatePayload, 0, len(cands))
	validCount := 0

	for _, c := range cands {
		res := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[materialpipeline.ConsolidatedCandidate, llm.VerifyVerdict]{
			kind: StepVerifyCandidate,
			run: func(stepCtx context.Context, cand materialpipeline.ConsolidatedCandidate, at flow.Attempt) flow.Result[llm.VerifyVerdict] {
				verdict, err := f.cfg.Provider.VerifyCandidate(stepCtx, llm.VerifyCandidateRequest{
					Ideas:       ideas,
					Candidate:   cand.Candidate,
					Language:    materialLanguage,
					Temperature: at.Temperature,
				})
				return flow.FromError(stepCtx, f.cfg.GenerateCause, verdict, err)
			},
		}, c)
		switch res.Effect {
		case flow.Proceed:
			if res.Value == llm.VerifyUnsupported {
				rc := string(ReasonVerifierUnsupported)
				out = append(out, m2m.CandidatePayload{
					Payload:    c.Raw,
					Status:     "dropped_irrelevant",
					ReasonCode: &rc,
				})
				continue
			}
			out = append(out, m2m.CandidatePayload{Payload: c.Raw})
			validCount++
		case flow.DegradeItem:
			rc := string(res.Reason)
			out = append(out, m2m.CandidatePayload{Payload: c.Raw, ReasonCode: &rc})
			validCount++
		default:
			if end, stopped := res.End(); stopped {
				return nil, 0, &end
			}
			end := flow.ChildEnd{State: flow.ChildFlowFailed, Step: res.Step, Cause: res.Cause, Reason: res.Reason}
			return nil, 0, &end
		}
	}
	return out, validCount, nil
}
