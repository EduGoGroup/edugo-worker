package review

import (
	"context"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// releaseClaimTimeout is the cap on releasing the lock, with its own context that does
// not inherit the message's cancellation (bug 0138).
const releaseClaimTimeout = 5 * time.Second

// reportFailure tells learning, once per run (minor 3), how the attempt ended: detail is
// the fine-grained cause (quality, time, service, data, unknown); the class derives from
// it (service for service; the rest, data). It is best-effort: if it is lost, the attempt
// is left orphaned and the sweep republishes it.
func (f *Flow) reportFailure(ctx context.Context, attemptID string, detail flow.Cause, reason flow.Reason, msg string) {
	if f.reporter == nil {
		return
	}
	class := m2m.RescueCauseData
	if detail == flow.CauseService {
		class = m2m.RescueCauseService
	}
	text := string(reason)
	if msg != "" {
		text += ": " + msg
	}
	out, err := m2m.SendReport(ctx, f.reporter, m2m.FailureReportRequest{
		TargetType: m2m.RescueTargetAttempt, TargetID: attemptID, Kind: m2m.RescueKindFailure,
		CauseClass: class, CauseDetail: string(detail), Error: text,
	})
	if err != nil {
		f.log.Warn(processor.FailureReportFailedLogMessage, "target_type", m2m.RescueTargetAttempt,
			"target_id", attemptID, "cause_class", class, "cause_detail", string(detail), "error", err.Error())
		return
	}
	f.log.Info(processor.FailureReportedLogMessage, "target_type", m2m.RescueTargetAttempt,
		"target_id", attemptID, "cause_class", class, "cause_detail", string(detail),
		"reason", string(reason), "status", out.Status)
}

// reportNotApplicable reports «no aplica» (AI turned off at the school).
func (f *Flow) reportNotApplicable(ctx context.Context, attemptID string) {
	processor.ReportNotApplicable(ctx, f.reporter, f.log, m2m.RescueTargetAttempt, attemptID)
}

// markCause extracts the fine-grained cause from an engine mark (`<step>_<cause>`): the
// last word, if it is a closed cause; otherwise unknown.
func markCause(reason string) flow.Cause {
	i := strings.LastIndex(reason, "_")
	if i < 0 {
		return flow.CauseUnknown
	}
	switch c := flow.Cause(reason[i+1:]); c {
	case flow.CauseQuality, flow.CauseTime, flow.CauseService, flow.CauseData, flow.CauseUnknown:
		return c
	}
	return flow.CauseUnknown
}

// releaseClaim releases the lock on a best-effort basis, with its own context and the
// releaseClaimTimeout cap. A failure is logged: the lock expires on its own in learning.
func (f *Flow) releaseClaim(ctx context.Context, attemptID, reason string) {
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseClaimTimeout)
	defer cancel()
	if err := f.learning.ReleaseClaim(relCtx, attemptID); err != nil {
		f.log.Warn("no se pudo liberar el candado (vencerá por TTL)",
			"attempt_id", attemptID, "motivo", err.Error(), "contexto", reason)
		return
	}
	f.log.Info("candado liberado", "attempt_id", attemptID, "motivo", reason)
}
