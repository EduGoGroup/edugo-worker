package material

import (
	"context"
	"errors"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
)

type phase2Stage int

const (
	stageDedupe phase2Stage = 1 + iota
	stageRelevance
	stageSelect
)

func (f *Flow) resolvePhase2Stage(ctx context.Context, hb *heartbeat, jobID string, reasonCode *string) (phase2Stage, []m2m.CandidateRecord, bool) {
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
			f.parkJob(ctx, hb, jobID, 1, string(flow.ReasonShutdown))
			return 0, nil, false
		}
		cause := f.translateLearning(ctx, err)
		if cause == flow.CauseService {
			f.parkJob(ctx, hb, jobID, 1, string(StepSelect)+"_service")
			return 0, nil, false
		}
		rc := "select_rejected_" + string(cause)
		f.failJob(ctx, hb, jobID, 2, composeFailureMessage(StepSelect, flow.Reason(rc), err), &rc)
		return 0, nil, false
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
		return reasonRank, cands, true
	}
	return trailRank, cands, true
}

func (f *Flow) runPhase2(ctx context.Context, hb *heartbeat, jobID string, stage phase2Stage, cands []m2m.CandidateRecord, tally flow.Tally, ownDegraded bool) {
	if stage <= stageDedupe && f.cfg.Reduce.Dedupe != nil {
		if _, err := f.cfg.Reduce.Dedupe.Run(ctx, jobID); err != nil {
			f.handleReduceError(ctx, hb, jobID, StepEmbed, err)
			return
		}
	}

	if stage <= stageRelevance && f.cfg.Reduce.Relevance != nil {
		relRep, err := f.cfg.Reduce.Relevance.Run(ctx, jobID)
		if err != nil {
			f.handleReduceError(ctx, hb, jobID, StepScoreRelevance, err)
			return
		}
		if relRep.Unscored > 0 {
			ownDegraded = true
		}
	}

	alreadySelected := countSelected(cands)
	selectedCount := alreadySelected
	if stage <= stageSelect {
		if alreadySelected == 0 {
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
					f.settlePhase2Failure(ctx, hb, jobID, selRes.Step, selRes.Effect, selRes.Reason, selRes.Err)
					return
				}
				selectedCount = selRes.Value.Selected
			}
		}
		if selectedCount == 0 {
			rc := string(ReasonNoSelected)
			f.failJob(ctx, hb, jobID, 2, jobReasonNoSelected, &rc)
			return
		}
	}

	if !ownDegraded && (cands == nil || (stage <= stageRelevance && f.cfg.Reduce.Relevance != nil) || (stage <= stageSelect && alreadySelected == 0)) {
		if latest, lerr := f.cfg.Store.ListCandidates(ctx, jobID); lerr == nil {
			cands = latest
		} else {
			f.log().Warn("no se pudieron releer candidatas antes de entregar", "job_id", jobID, "error", lerr.Error())
		}
	}
	if !ownDegraded && hasUnscoredCandidate(cands) {
		ownDegraded = true
	}

	reJob, err := f.cfg.Store.GetJob(ctx, jobID)
	if err != nil {
		if ctx.Err() != nil {
			f.parkJob(ctx, hb, jobID, 1, string(flow.ReasonShutdown))
			return
		}
		cause := f.translateLearning(ctx, err)
		if cause == flow.CauseService {
			f.parkJob(ctx, hb, jobID, 1, string(StepDeliver)+"_service")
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
	if reJob != nil && reJob.ChunkCounts["failed"] > tally.Failed {
		tally.Failed = reJob.ChunkCounts["failed"]
	}

	var outcome *string
	if flow.Close(tally, selectedCount > 0, ownDegraded) == flow.FlowDoneDegraded {
		o := m2m.JobOutcomeDegraded
		outcome = &o
	}
	var deliverConflict bool
	delRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[struct{}, string]{
		kind: StepDeliver,
		run: func(stepCtx context.Context, _ struct{}, _ flow.Attempt) flow.Result[string] {
			deliverConflict = false
			id, _, derr := f.cfg.Store.DeliverJob(stepCtx, jobID, outcome, nil)
			if derr != nil {
				if errors.Is(derr, m2m.ErrPipelineConflict) {
					deliverConflict = true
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
		f.settlePhase2Failure(ctx, hb, jobID, delRes.Step, delRes.Effect, delRes.Reason, delRes.Err)
		return
	}
	if deliverConflict {
		f.log().Info("entrega omitida por conflicto de estado (409)", "job_id", jobID)
		return
	}
	f.log().Info("fase 2 completa: draft entregado", "job_id", jobID, "assessment_id", delRes.Value)
}

func (f *Flow) settlePhase2Failure(ctx context.Context, hb *heartbeat, jobID string, step flow.StepKind, effect flow.Effect, reason flow.Reason, err error) {
	if effect == flow.ParkFlow {
		f.parkJob(ctx, hb, jobID, 1, string(reason))
		return
	}
	f.settleFailure(ctx, hb, jobID, 2, step, effect, reason, err)
}

func (f *Flow) handleReduceError(ctx context.Context, hb *heartbeat, jobID string, defaultStep flow.StepKind, err error) {
	var stopErr *reduce.StepStopError
	if errors.As(err, &stopErr) {
		f.settlePhase2Failure(ctx, hb, jobID, stopErr.Step, stopErr.Effect, stopErr.Reason, stopErr.Err)
		return
	}
	if ctx.Err() != nil {
		f.parkJob(ctx, hb, jobID, 1, string(flow.ReasonShutdown))
		return
	}
	cause := f.translateLearning(ctx, err)
	if cause == flow.CauseService {
		f.parkJob(ctx, hb, jobID, 1, string(defaultStep)+"_service")
		return
	}
	rc := reduceFailureReason(defaultStep, cause)
	f.failJob(ctx, hb, jobID, 2, composeFailureMessage(defaultStep, flow.Reason(rc), err), &rc)
}

func reduceFailureReason(defaultStep flow.StepKind, cause flow.Cause) string {
	switch defaultStep {
	case StepEmbed:
		return "embed_exhausted_" + string(cause)
	case StepScoreRelevance, StepSelect:
		return "select_rejected_" + string(cause)
	default:
		return string(defaultStep) + "_" + string(cause)
	}
}

func countSelected(cands []m2m.CandidateRecord) int {
	n := 0
	for _, c := range cands {
		if c.Status == "selected" {
			n++
		}
	}
	return n
}

func hasUnscoredCandidate(cands []m2m.CandidateRecord) bool {
	for _, c := range cands {
		if c.Status != "candidate" || c.Score != nil {
			continue
		}
		if p, err := materialpipeline.ValidateCandidatePayload(c.Payload); err == nil && p != nil {
			return true
		}
	}
	return false
}
