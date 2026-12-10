package bootstrap

import (
	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/rabbit"
)

// DeadLetterLogMessage is the log line of a message sent to the dead-letter queue. The
// scripts under scripts/e2e look for it verbatim.
const DeadLetterLogMessage = "Mensaje enviado a la cola muerta"

// EveryErrorIsFinal classifies any non-nil error as permanent at the transport layer.
// The flows manage their own retries on the engine, so a handler error is always an
// unreadable message: it dead-letters on the first failure with x-dead-reason=permanent,
// while ctx.Err() != nil during shutdown still requeues in edugo-shared.
func EveryErrorIsFinal(err error) bool {
	return err != nil
}

// WithTransportHooks returns the consumer configuration of a lane: the queue is only
// transport, so every handler failure is final (no transport retries, no retry hook) and
// each dead-lettered message leaves one log line.
//
// The hook is called from several goroutines; it only uses the logger, which is safe
// for concurrent use.
func WithTransportHooks(cfg rabbit.ConsumerConfig, log logger.Logger) rabbit.ConsumerConfig {
	cfg.IsPermanent = EveryErrorIsFinal
	cfg.OnRetry = nil
	cfg.OnDeadLetter = func(ev rabbit.FailureEvent) {
		log.Error(DeadLetterLogMessage, deadLetterFields(ev)...)
	}
	return cfg
}

// deadLetterFields builds the fields of the dead-letter line. The hash and the size of
// the body identify a message that carries nothing readable (a broken JSON).
func deadLetterFields(ev rabbit.FailureEvent) []any {
	errText := ""
	if ev.Err != nil {
		errText = ev.Err.Error()
	}
	return []any{
		"queue", ev.Queue,
		"reason", ev.Reason,
		"error", errText,
		"body_size", ev.BodySize,
		"body_hash", ev.BodyHash,
	}
}
