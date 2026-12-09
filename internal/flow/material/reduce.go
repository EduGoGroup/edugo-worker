package material

import (
	"context"
	"errors"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
)

type phase2Stage int

const (
	stageDedupe phase2Stage = 1 + iota
	stageRelevance
	stageSelect
)

func (f *Flow) resolvePhase2Stage(ctx context.Context, hb *heartbeat, jobID string, reasonCode *string) (phase2Stage, bool) {
	var reasonRank phase2Stage
	if reasonCode != nil {
		switch *reasonCode {
		case "embed_service", "judge_pair_service":
			reasonRank = stageDedupe
		case "score_relevance_service":
			reasonRank = stageRelevance
		case "select_service", "deliver_service":
			reasonRank = stageSelect
		}
	}

	cands, err := f.cfg.Store.ListCandidates(ctx, jobID)
	if err != nil {
		if ctx.Err() != nil {
			f.parkJob(ctx, hb, jobID, 2, string(flow.ReasonShutdown))
			return 0, false
		}
		cause := f.translateLearning(ctx, err)
		if cause == flow.CauseService {
			f.parkJob(ctx, hb, jobID, 2, string(StepSelect)+"_service")
			return 0, false
		}
		rc := "select_rejected_" + string(cause)
		f.failJob(ctx, hb, jobID, 2, composeFailureMessage(StepSelect, flow.Reason(rc), err), &rc)
		return 0, false
	}

	trailRank := stageDedupe
	for _, c := range cands {
		if c.Status == "selected" {
			trailRank = stageSelect
			break
		}
		if c.Score != nil {
			trailRank = stageRelevance
		}
	}
	if reasonRank > trailRank {
		return reasonRank, true
	}
	return trailRank, true
}

func (f *Flow) runPhase2(ctx context.Context, hb *heartbeat, jobID string, stage phase2Stage, degraded bool, degradedReason flow.Reason) {
	if stage <= stageDedupe && f.cfg.Reduce.Dedupe != nil {
		if _, err := f.cfg.Reduce.Dedupe.Run(ctx, jobID); err != nil {
			f.handleReduceError(ctx, hb, jobID, StepEmbed, err)
			return
		}
	}

	if stage <= stageRelevance && f.cfg.Reduce.Relevance != nil {
		if _, err := f.cfg.Reduce.Relevance.Run(ctx, jobID); err != nil {
			f.handleReduceError(ctx, hb, jobID, StepScoreRelevance, err)
			return
		}
	}

	if stage <= stageSelect {
		if f.cfg.Reduce.Quality != nil {
			if _, err := f.cfg.Reduce.Quality.Run(ctx, jobID); err != nil {
				f.handleReduceError(ctx, hb, jobID, StepSelect, err)
				return
			}
		}
		if f.cfg.Reduce.Selection != nil {
			selRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[int, reduce.SelectionReport]{
				kind: StepSelect,
				run: func(stepCtx context.Context, target int, _ flow.Attempt) flow.Result[reduce.SelectionReport] {
					rep, err := f.cfg.Reduce.Selection.Run(stepCtx, jobID, target)
					return flow.FromError(stepCtx, f.cfg.LearningCause, rep, err)
				},
			}, f.cfg.Reduce.TargetQuestionsDefault)
			if selRes.Effect != flow.Proceed {
				f.settleFailure(ctx, hb, jobID, 2, selRes.Step, selRes.Effect, selRes.Reason, selRes.Err)
				return
			}
			if selRes.Value.Selected == 0 {
				rc := string(ReasonNoSelected)
				f.failJob(ctx, hb, jobID, 2, jobReasonNoSelected, &rc)
				return
			}
		}
	}

	reJob, err := f.cfg.Store.GetJob(ctx, jobID)
	if err != nil {
		if ctx.Err() != nil {
			f.parkJob(ctx, hb, jobID, 2, string(flow.ReasonShutdown))
			return
		}
		cause := f.translateLearning(ctx, err)
		if cause == flow.CauseService {
			f.parkJob(ctx, hb, jobID, 2, string(StepDeliver)+"_service")
			return
		}
		if cause == flow.CauseData {
			return
		}
		rc := "draft_rejected_" + string(cause)
		f.failJob(ctx, hb, jobID, 2, composeFailureMessage(StepDeliver, flow.Reason(rc), err), &rc)
		return
	}
	if reJob != nil && (reJob.Status != "processing" || reJob.AssessmentID != nil || reJob.WaitingOn != nil) {
		f.log().Info("entrega omitida: el job ya cambió de estado o tiene borrador",
			"job_id", jobID, "status", reJob.Status)
		return
	}

	var outcome, reasonCode *string
	if degraded {
		o := m2m.JobOutcomeDegraded
		outcome = &o
		if degradedReason != "" {
			r := string(degradedReason)
			reasonCode = &r
		}
	}
	delRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[struct{}, string]{
		kind: StepDeliver,
		run: func(stepCtx context.Context, _ struct{}, _ flow.Attempt) flow.Result[string] {
			id, _, derr := f.cfg.Store.DeliverJob(stepCtx, jobID, outcome, reasonCode)
			if derr != nil {
				if errors.Is(derr, m2m.ErrPipelineConflict) {
					return flow.Pass("")
				}
				if errors.Is(derr, m2m.ErrNoSelectedCandidates) {
					return flow.Fail[string](flow.CauseData, derr)
				}
				return flow.FromError(stepCtx, f.cfg.LearningCause, "", derr)
			}
			return flow.Pass(id)
		},
	}, struct{}{})
	if delRes.Effect != flow.Proceed {
		if errors.Is(delRes.Err, m2m.ErrNoSelectedCandidates) {
			rc := string(ReasonNoSelected)
			f.failJob(ctx, hb, jobID, 2, composeFailureMessage(StepDeliver, ReasonNoSelected, delRes.Err), &rc)
			return
		}
		f.settleFailure(ctx, hb, jobID, 2, delRes.Step, delRes.Effect, delRes.Reason, delRes.Err)
		return
	}
	f.log().Info("fase 2 completa: draft entregado", "job_id", jobID, "assessment_id", delRes.Value)
}

func (f *Flow) handleReduceError(ctx context.Context, hb *heartbeat, jobID string, defaultStep flow.StepKind, err error) {
	var stopErr *reduce.StepStopError
	if errors.As(err, &stopErr) {
		f.settleFailure(ctx, hb, jobID, 2, stopErr.Step, stopErr.Effect, stopErr.Reason, stopErr.Err)
		return
	}
	if ctx.Err() != nil {
		f.parkJob(ctx, hb, jobID, 2, string(flow.ReasonShutdown))
		return
	}
	cause := f.translateLearning(ctx, err)
	if cause == flow.CauseService {
		f.parkJob(ctx, hb, jobID, 2, string(defaultStep)+"_service")
		return
	}
	rc := string(defaultStep) + "_" + string(cause)
	f.failJob(ctx, hb, jobID, 2, composeFailureMessage(defaultStep, flow.Reason(rc), err), &rc)
}
