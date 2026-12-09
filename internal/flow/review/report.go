package review

import (
	"context"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// releaseClaimTimeout es el tope de la liberación del candado, con un contexto propio que
// no hereda la cancelación del mensaje (bug 0138).
const releaseClaimTimeout = 5 * time.Second

// reportFailure avisa a learning, una sola vez por ejecución (menor 3), cómo acabó el
// intento: detail es la causa fina (quality, time, service, data, unknown); la clase sale
// de ella (service con service; las demás, data). Es de mejor esfuerzo: si se pierde, el
// intento sale huérfano y el barrido lo republica.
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

// reportNotApplicable avisa «no aplica» (la IA apagada en la escuela).
func (f *Flow) reportNotApplicable(ctx context.Context, attemptID string) {
	processor.ReportNotApplicable(ctx, f.reporter, f.log, m2m.RescueTargetAttempt, attemptID)
}

// markCause saca la causa fina de una marca del motor (`<paso>_<causa>`): la última
// palabra, si es una causa cerrada; si no, unknown.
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

// releaseClaim suelta el candado de mejor esfuerzo, con un contexto propio y tope
// releaseClaimTimeout. Un fallo se loguea: el candado vence solo en learning.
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
