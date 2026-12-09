package material

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

const maxSummaryWords = 120

type digestOutput struct {
	digest        *llm.DigestChunkResult
	artifactsJSON json.RawMessage
}

type chunkWork struct {
	chunk         *m2m.NextChunk
	summary       string
	artifactsJSON json.RawMessage
	payloads      []m2m.CandidatePayload
}

// runPhase1 ejecuta el bucle de digestión y generación por cada chunk pendiente.
func (f *Flow) runPhase1(ctx context.Context, hb *heartbeat, jobID string) (bool, bool, flow.Reason) {
	var (
		tally          flow.Tally
		degradedReason flow.Reason
	)
	recordStep := stepFunc[flow.Ended[*chunkWork], struct{}]{
		kind: StepRecordChunk,
		run: func(stepCtx context.Context, ended flow.Ended[*chunkWork], _ flow.Attempt) flow.Result[struct{}] {
			return f.recordChunk(stepCtx, jobID, ended.Child, ended.End)
		},
	}

	for {
		nextRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[struct{}, *m2m.NextChunk]{
			kind: StepNextChunk,
			run: func(stepCtx context.Context, _ struct{}, _ flow.Attempt) flow.Result[*m2m.NextChunk] {
				c, err := f.cfg.Store.GetNextPendingChunk(stepCtx, jobID)
				return flow.FromError(stepCtx, f.cfg.LearningCause, c, err)
			},
		}, struct{}{})
		if nextRes.Effect != flow.Proceed {
			f.settleFailure(ctx, hb, jobID, 1, nextRes.Step, nextRes.Effect, nextRes.Reason, nextRes.Err)
			return false, false, ""
		}
		if nextRes.Value == nil {
			break
		}

		work := &chunkWork{chunk: nextRes.Value}
		t, stopped := flow.Children(ctx, f.cfg.Engine, Kind, []*chunkWork{work}, func(cCtx context.Context, w *chunkWork) flow.ChildEnd {
			end := f.processChunk(cCtx, jobID, w)
			if (end.State == flow.ChildDegraded || end.State == flow.ChildFailed) && degradedReason == "" {
				degradedReason = end.Reason
			}
			return end
		}, recordStep)
		tally.Done += t.Done
		tally.Degraded += t.Degraded
		tally.Failed += t.Failed
		tally.Waiting += t.Waiting

		if stopped != nil {
			if stopped.State == flow.ChildParked {
				f.parkJob(ctx, hb, jobID, 1, string(stopped.Reason))
				return false, false, ""
			}
			rc := string(stopped.Reason)
			f.failJob(ctx, hb, jobID, 1, composeFailureMessage(stopped.Step, stopped.Reason, nil), &rc)
			return false, false, ""
		}
	}

	var closedByOther bool
	closeRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[struct{}, struct{}]{
		kind: StepClosePhase1,
		run: func(stepCtx context.Context, _ struct{}, _ flow.Attempt) flow.Result[struct{}] {
			err := f.cfg.Store.UpdateJobStatus(stepCtx, jobID, "processing", 1, nil)
			if errors.Is(err, m2m.ErrPipelineConflict) {
				closedByOther = true
				return flow.Pass(struct{}{})
			}
			return flow.FromError(stepCtx, f.cfg.LearningCause, struct{}{}, err)
		},
	}, struct{}{})
	if closeRes.Effect != flow.Proceed {
		f.settleFailure(ctx, hb, jobID, 1, closeRes.Step, closeRes.Effect, closeRes.Reason, closeRes.Err)
		return false, false, ""
	}
	if closedByOther {
		f.log().Info("el job ya cerró fase 1 por otro worker (409), se detiene limpio", "job_id", jobID)
		return false, false, ""
	}

	degraded := tally.Degraded > 0 || tally.Failed > 0
	return true, degraded, degradedReason
}

func (f *Flow) processChunk(ctx context.Context, jobID string, work *chunkWork) flow.ChildEnd {
	chunk := work.chunk
	digestRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[*m2m.NextChunk, *digestOutput]{
		kind: StepDigestChunk,
		run: func(stepCtx context.Context, ch *m2m.NextChunk, at flow.Attempt) flow.Result[*digestOutput] {
			digest, err := f.cfg.Provider.DigestChunk(stepCtx, llm.DigestChunkInput{
				ChunkText:   ch.ChunkText,
				PrevSummary: ch.PrevSummary,
				Language:    materialLanguage,
				Temperature: at.Temperature,
			})
			if err != nil {
				return flow.FromError[*digestOutput](stepCtx, f.cfg.GenerateCause, nil, err)
			}
			digest.Artifacts = materialpipeline.NormalizeChunkArtifacts(digest.Artifacts)
			artifactsJSON, merr := digest.Artifacts.Marshal()
			if merr != nil {
				return flow.Retry[*digestOutput](flow.CauseQuality, fmt.Errorf("%w: %v", llm.ErrLLMQuality, merr))
			}
			if _, verr := materialpipeline.ValidateChunkArtifacts(artifactsJSON); verr != nil {
				return flow.Retry[*digestOutput](flow.CauseQuality, fmt.Errorf("%w: %v", llm.ErrLLMQuality, verr))
			}
			if verr := validateSummary(digest.Summary); verr != nil {
				return flow.Retry[*digestOutput](flow.CauseQuality, fmt.Errorf("%w: %v", llm.ErrLLMQuality, verr))
			}
			return flow.Pass(&digestOutput{digest: digest, artifactsJSON: artifactsJSON})
		},
	}, chunk)
	if end, stopped := digestRes.End(); stopped {
		return end
	}

	work.summary = digestRes.Value.digest.Summary
	work.artifactsJSON = digestRes.Value.artifactsJSON

	kept, proposeReason, stop := f.runPropose(ctx, jobID, chunk, digestRes.Value.digest.Artifacts)
	if stop != nil {
		return *stop
	}
	payloads, validCount, stop := f.runVerify(ctx, jobID, chunk, digestRes.Value.digest.Artifacts, kept)
	if stop != nil {
		return *stop
	}
	work.payloads = payloads

	if proposeReason != "" {
		return flow.ChildEnd{State: flow.ChildDegraded, Step: StepConsolidateCandidates, Reason: proposeReason}
	}
	if validCount == 0 {
		return flow.ChildEnd{State: flow.ChildDegraded, Step: StepVerifyCandidate, Reason: ReasonNoValidCandidates}
	}
	return flow.ChildEnd{State: flow.ChildDone}
}

func (f *Flow) recordChunk(ctx context.Context, jobID string, work *chunkWork, end flow.ChildEnd) flow.Result[struct{}] {
	chunk := work.chunk
	if end.State == flow.ChildFailed {
		rc := string(end.Reason)
		err := f.cfg.Store.MarkChunkFailed(ctx, chunk.ChunkID, "chunk aislado: "+rc, &rc)
		if errors.Is(err, m2m.ErrPipelineConflict) {
			return flow.Pass(struct{}{})
		}
		return flow.FromError(ctx, f.cfg.LearningCause, struct{}{}, err)
	}
	var rc *string
	if end.State == flow.ChildDegraded && end.Reason != "" {
		s := string(end.Reason)
		rc = &s
	}
	summary := work.summary
	err := f.cfg.Store.SaveChunkArtifacts(ctx, chunk.ChunkID, &summary, work.artifactsJSON, rc, work.payloads)
	if errors.Is(err, m2m.ErrPipelineConflict) {
		return flow.Pass(struct{}{})
	}
	if err == nil {
		f.log().Info("chunk procesado (fase 1)", "job_id", jobID, "chunk_id", chunk.ChunkID, "seq", chunk.Seq)
	}
	return flow.FromError(ctx, f.cfg.LearningCause, struct{}{}, err)
}

func validateSummary(summary string) error {
	s := strings.TrimSpace(summary)
	if s == "" {
		return errors.New("summary vacío")
	}
	if n := len(strings.Fields(s)); n > maxSummaryWords {
		return fmt.Errorf("summary de %d palabras excede el máximo de %d", n, maxSummaryWords)
	}
	return nil
}
