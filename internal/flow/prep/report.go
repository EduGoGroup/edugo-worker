package prep

import (
	"context"

	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// sendReport tells learning how the preparation ended: detail is the fine-grained cause
// (quality, time, service, data, unknown) and the class derives from it (service for
// service; the rest, data). The reason goes first in the text, which ends up in the row's
// last_error. It goes out with its own context (m2m.SendReport), so the message's
// cancellation does not cut it. Without a reporter it does nothing.
func (f *Flow) sendReport(ctx context.Context, questionID string, detail flow.Cause, reason flow.Reason, msg string) (m2m.FailureReportResponse, error) {
	if f.reporter == nil {
		return m2m.FailureReportResponse{}, nil
	}
	class := m2m.RescueCauseData
	if detail == flow.CauseService {
		class = m2m.RescueCauseService
	}
	text := string(reason)
	if msg != "" {
		text += ": " + msg
	}
	return m2m.SendReport(ctx, f.reporter, m2m.FailureReportRequest{
		TargetType: m2m.RescueTargetQuestion, TargetID: questionID, Kind: m2m.RescueKindFailure,
		CauseClass: class, CauseDetail: string(detail), Error: text,
	})
}

// reportParked reports service for a parked preparation. It is best-effort: if it is
// lost, the question is left orphaned and the sweep republishes it anyway.
func (f *Flow) reportParked(ctx context.Context, questionID string, reason flow.Reason, msg string) {
	if f.reporter == nil {
		return
	}
	out, err := f.sendReport(ctx, questionID, flow.CauseService, reason, msg)
	if err != nil {
		f.logReportLost(questionID, flow.CauseService, reason, err)
		return
	}
	f.logReported(questionID, flow.CauseService, reason, out.Status)
}

func (f *Flow) logReported(questionID string, detail flow.Cause, reason flow.Reason, status string) {
	f.log.Info(processor.FailureReportedLogMessage, "target_type", m2m.RescueTargetQuestion,
		"target_id", questionID, "cause_class", reportClass(detail), "cause_detail", string(detail),
		"reason", string(reason), "status", status)
}

func (f *Flow) logReportLost(questionID string, detail flow.Cause, reason flow.Reason, err error) {
	f.log.Warn(processor.FailureReportFailedLogMessage, "target_type", m2m.RescueTargetQuestion,
		"target_id", questionID, "cause_class", reportClass(detail), "cause_detail", string(detail),
		"reason", string(reason), "error", errText(err))
}

func reportClass(detail flow.Cause) string {
	if detail == flow.CauseService {
		return m2m.RescueCauseService
	}
	return m2m.RescueCauseData
}

// reportOff reports «no aplica» (AI turned off at the school) over the question.
func (f *Flow) reportOff(ctx context.Context, questionID string) {
	processor.ReportNotApplicable(ctx, f.reporter, f.log, m2m.RescueTargetQuestion, questionID)
}
