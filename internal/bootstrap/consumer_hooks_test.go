package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/rabbit"

	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
)

type logLine struct {
	level  string
	msg    string
	fields map[string]any
}

// recordingLogger guarda cada línea con sus campos, para afirmar sobre ellas.
type recordingLogger struct {
	mu    sync.Mutex
	lines []logLine
}

func (l *recordingLogger) record(level, msg string, kv []any) {
	fields := make(map[string]any, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		fields[fmt.Sprint(kv[i])] = kv[i+1]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, logLine{level: level, msg: msg, fields: fields})
}

func (l *recordingLogger) Debug(msg string, kv ...any) { l.record("debug", msg, kv) }
func (l *recordingLogger) Info(msg string, kv ...any)  { l.record("info", msg, kv) }
func (l *recordingLogger) Warn(msg string, kv ...any)  { l.record("warn", msg, kv) }
func (l *recordingLogger) Error(msg string, kv ...any) { l.record("error", msg, kv) }
func (l *recordingLogger) Fatal(msg string, kv ...any) { l.record("fatal", msg, kv) }
func (l *recordingLogger) Sync() error                 { return nil }
func (l *recordingLogger) With(...any) logger.Logger   { return l }

func assertFields(t *testing.T, line logLine, want map[string]any) {
	t.Helper()
	for key, value := range want {
		got, ok := line.fields[key]
		if !ok {
			t.Errorf("line %q: missing field %q", line.msg, key)
			continue
		}
		if got != value {
			t.Errorf("line %q: field %q = %v, want %v", line.msg, key, got, value)
		}
	}
}

// TestConsumerHooks_DeadLetterLineWithoutRetryFields: the queue is only transport. The
// dead-letter line goes out once, without the retry fields, and there is no retry hook.
func TestConsumerHooks_DeadLetterLineWithoutRetryFields(t *testing.T) {
	t.Parallel()
	log := &recordingLogger{}
	base := rabbit.ConsumerConfig{
		Name: "edugo-worker", PrefetchCount: 5, DLQ: rabbit.DLQConfig{Enabled: true},
		OnRetry: func(rabbit.FailureEvent) {},
	}

	cfg := WithTransportHooks(base, log)

	if cfg.Name != base.Name || cfg.PrefetchCount != base.PrefetchCount || cfg.DLQ != base.DLQ {
		t.Fatalf("the rest of the config must survive: %+v", cfg)
	}
	if base.IsPermanent != nil || base.OnRetry == nil || base.OnDeadLetter != nil {
		t.Fatal("the config received must not be mutated")
	}
	if cfg.OnRetry != nil {
		t.Fatal("OnRetry must be nil: the transport never retries")
	}
	if cfg.OnDeadLetter == nil {
		t.Fatal("OnDeadLetter must be wired")
	}

	cfg.OnDeadLetter(rabbit.FailureEvent{
		Err: fmt.Errorf("%w: broken", processor.ErrUnroutableMessage), Queue: "review.queue", Retry: 2,
		MaxRetries: 3, Backoff: 10 * time.Second, Reason: rabbit.DeadReasonPermanent, BodySize: 7, BodyHash: "0123456789ab",
	})

	if len(log.lines) != 1 {
		t.Fatalf("expected 1 log line, got %d", len(log.lines))
	}
	dead := log.lines[0]
	if dead.level != "error" || dead.msg != DeadLetterLogMessage {
		t.Errorf("unexpected dead letter line: %s %q", dead.level, dead.msg)
	}
	assertFields(t, dead, map[string]any{
		"queue": "review.queue", "reason": rabbit.DeadReasonPermanent,
		"error": "mensaje no enrutable: broken", "body_size": 7, "body_hash": "0123456789ab",
	})
	for _, gone := range []string{"retry", "max_retries", "backoff"} {
		if _, ok := dead.fields[gone]; ok {
			t.Errorf("the dead letter line must not carry %q: %+v", gone, dead.fields)
		}
	}
	if len(dead.fields) != 5 {
		t.Errorf("the dead letter line carries %d fields, want 5: %+v", len(dead.fields), dead.fields)
	}
}

func TestConsumerHooks_NilErrorDoesNotPanic(t *testing.T) {
	t.Parallel()
	log := &recordingLogger{}
	cfg := WithTransportHooks(rabbit.ConsumerConfig{}, log)

	cfg.OnDeadLetter(rabbit.FailureEvent{Queue: "q", Reason: rabbit.DeadReasonPermanent})

	if len(log.lines) != 1 || log.lines[0].fields["error"] != "" {
		t.Fatalf("unexpected lines: %+v", log.lines)
	}
}

func TestTransportHooks_EveryErrorIsFinal(t *testing.T) {
	t.Parallel()
	cfg := WithTransportHooks(rabbit.ConsumerConfig{DLQ: rabbit.DLQConfig{Enabled: true}}, &recordingLogger{})

	if cfg.IsPermanent == nil {
		t.Fatal("IsPermanent must be wired")
	}
	if cfg.IsPermanent(nil) {
		t.Error("nil error must not be permanent")
	}

	cases := []struct {
		name string
		err  error
	}{
		{name: "transient", err: errors.New("model is down")},
		{name: "io_eof", err: io.EOF},
		{name: "deadline_exceeded", err: context.DeadlineExceeded},
		{name: "unroutable", err: fmt.Errorf("%w: broken", processor.ErrUnroutableMessage)},
		{name: "arbitrary", err: errors.New("unexpected transport error")},
	}
	for _, tc := range cases {
		if !cfg.IsPermanent(tc.err) {
			t.Errorf("%s: expected IsPermanent(%v) == true", tc.name, tc.err)
		}
	}
}
