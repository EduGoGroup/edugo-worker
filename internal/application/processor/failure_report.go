package processor

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

// Líneas de log del aviso a learning (HU-IA.6). Son estables: los guiones las buscan.
const (
	FailureReportedLogMessage           = "aviso de fallo enviado a learning"
	FailureReportFailedLogMessage       = "no se pudo avisar el fallo a learning"
	NotApplicableReportedLogMessage     = "aviso «no aplica» enviado a learning"
	NotApplicableReportFailedLogMessage = "no se pudo avisar «no aplica» a learning"
)

// FailureReporter es la porción del cliente de rescate que usan el aviso y el «no
// aplica». *m2m.LearningRescueClient la satisface.
type FailureReporter = m2m.FailureReporter

// MessageProcessor es lo que el handler del consumer llama con cada cuerpo: el
// registry, o el decorador que lo envuelve.
type MessageProcessor interface {
	Process(ctx context.Context, payload []byte) error
}

// FailureReportingProcessor wraps the registry and tells learning when a review or a
// preparation message dies (decision 4 of HU-IA.6). The queue is only transport: every
// handler error dead-letters at once, so every error is the message's death and there is
// no delivery counter to read. A malformed event is a data failure; any other error, a
// service one. The flows report their own outcomes and only return an error for a
// malformed event, so in practice this is the report of a malformed event that still
// carries its target id. One edge is left open: an error that arrives with the context
// cancelled (a shutdown) goes back to its queue instead of dying, and it is still reported.
// The report is best-effort and never changes the returned error.
// The material does not report (P11), nor does an unroutable message or one without an
// id: it stays in the dead-letter queue.
type FailureReportingProcessor struct {
	next     MessageProcessor
	reporter FailureReporter
	logger   logger.Logger
}

// NewFailureReportingProcessor builds the decorator. Without a reporter it only returns
// the error.
func NewFailureReportingProcessor(next MessageProcessor, reporter FailureReporter, log logger.Logger) *FailureReportingProcessor {
	return &FailureReportingProcessor{next: next, reporter: reporter, logger: log}
}

// Process satisface MessageProcessor.
func (p *FailureReportingProcessor) Process(ctx context.Context, payload []byte) error {
	err := p.next.Process(ctx, payload)
	if err == nil || p.reporter == nil || errors.Is(err, ErrUnroutableMessage) {
		return err
	}
	cause := m2m.RescueCauseService
	if errors.Is(err, ErrMalformedEvent) {
		cause = m2m.RescueCauseData
	}
	targetType, targetID := failureTarget(payload)
	if targetID == "" {
		return err
	}
	req := m2m.FailureReportRequest{
		TargetType: targetType, TargetID: targetID, Kind: m2m.RescueKindFailure,
		CauseClass: cause, Error: err.Error(),
	}
	out, reportErr := m2m.SendReport(ctx, p.reporter, req)
	if reportErr != nil {
		p.logger.Warn(FailureReportFailedLogMessage, "target_type", targetType, "target_id", targetID,
			"cause_class", cause, "error", reportErr.Error())
		return err
	}
	p.logger.Info(FailureReportedLogMessage, "target_type", targetType, "target_id", targetID,
		"cause_class", cause, "status", out.Status)
	return err
}

// failureTarget saca el destino del cuerpo: el intento de una revisión o la pregunta de
// una preparación. Cualquier otro evento (el material) no tiene destino.
func failureTarget(payload []byte) (targetType, targetID string) {
	var body struct {
		EventType string `json:"event_type"`
		Payload   struct {
			AttemptID  string `json:"attempt_id"`
			QuestionID string `json:"question_id"`
		} `json:"payload"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return "", ""
	}
	switch body.EventType {
	case EventTypeAttemptReviewRequested:
		return m2m.RescueTargetAttempt, body.Payload.AttemptID
	case events.EventTypeQuestionPrepRequested:
		return m2m.RescueTargetQuestion, body.Payload.QuestionID
	}
	return "", ""
}

// ReportNotApplicable reports «no aplica» (AI turned off at the school, decision 6). It is
// best-effort: the caller acks the message even if the report fails. It is used by the
// preparation and the review flows.
func ReportNotApplicable(ctx context.Context, r FailureReporter, log logger.Logger, targetType, targetID string) {
	if r == nil {
		return
	}
	out, err := m2m.SendReport(ctx, r, m2m.FailureReportRequest{
		TargetType: targetType, TargetID: targetID, Kind: m2m.RescueKindNotApplicable,
	})
	if err != nil {
		log.Warn(NotApplicableReportFailedLogMessage, "target_type", targetType, "target_id", targetID, "error", err.Error())
		return
	}
	log.Info(NotApplicableReportedLogMessage, "target_type", targetType, "target_id", targetID, "status", out.Status)
}
