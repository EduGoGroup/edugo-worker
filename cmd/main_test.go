package main

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/EduGoGroup/edugo-shared/logger"
	rabbit "github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/config"
)

type nopLogger struct{}

func (nopLogger) Debug(string, ...any)        {}
func (nopLogger) Info(string, ...any)         {}
func (nopLogger) Warn(string, ...any)         {}
func (nopLogger) Error(string, ...any)        {}
func (nopLogger) Fatal(string, ...any)        {}
func (nopLogger) Sync() error                 { return nil }
func (l nopLogger) With(...any) logger.Logger { return l }

func TestBuildLaneConsumerConfig(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{}
	queuesCfg := cfg.GetQueuesConfigWithDefaults()
	baseDLQ := rabbit.DLQConfig{
		Enabled:       true,
		MaxRetries:    3,
		DLXExchange:   "edugo_dlx",
		DLXRoutingKey: "review.dlq",
	}

	specs := defaultLaneSpecs(queuesCfg, baseDLQ)
	byName := make(map[string]laneSpec, len(specs))
	for _, s := range specs {
		byName[s.name] = s
	}

	t.Run("review disables transport retries and uses transport hooks (HU-WORKER.2)", func(t *testing.T) {
		got := buildLaneConsumerConfig(byName["review"], 5, baseDLQ, nopLogger{})
		if got.DLQ.MaxRetries != 0 || got.DLQ.DLXRoutingKey != byName["review"].dlxKey {
			t.Fatalf("review DLQ = %+v, want MaxRetries 0 and its own routing key", got.DLQ)
		}
		if got.IsPermanent == nil || !got.IsPermanent(errors.New("transient model failure")) {
			t.Error("review IsPermanent(transient) = false, want true (WithTransportHooks)")
		}
	})

	t.Run("material disables transport retries and uses transport hooks", func(t *testing.T) {
		spec, ok := byName["material"]
		if !ok {
			t.Fatal("missing material lane spec")
		}

		got := buildLaneConsumerConfig(spec, 5, baseDLQ, nopLogger{})

		if got.Name != "edugo-worker-material" {
			t.Errorf("Name = %q, want %q", got.Name, "edugo-worker-material")
		}
		if got.AutoAck {
			t.Error("AutoAck = true, want false")
		}
		if got.PrefetchCount != 5 {
			t.Errorf("PrefetchCount = %d, want 5", got.PrefetchCount)
		}
		if got.DLQ.MaxRetries != 0 {
			t.Fatalf("material DLQ.MaxRetries = %d, want 0", got.DLQ.MaxRetries)
		}
		if got.DLQ.DLXRoutingKey != queuesCfg.MaterialAssessmentDLQName() {
			t.Errorf("material DLQ.DLXRoutingKey = %q, want %q", got.DLQ.DLXRoutingKey, queuesCfg.MaterialAssessmentDLQName())
		}
		if baseDLQ.MaxRetries != 3 {
			t.Errorf("baseDLQ.MaxRetries was mutated to %d, want 3", baseDLQ.MaxRetries)
		}
		if got.IsPermanent == nil || got.OnRetry == nil || got.OnDeadLetter == nil {
			t.Fatalf("expected all consumer hooks attached: %+v", got)
		}
		if got.IsPermanent(nil) {
			t.Error("IsPermanent(nil) = true, want false")
		}
		if !got.IsPermanent(errors.New("transient model failure")) {
			t.Error("material IsPermanent(transient) = false, want true (WithTransportHooks)")
		}
		if !got.IsPermanent(io.EOF) {
			t.Error("material IsPermanent(io.EOF) = false, want true (WithTransportHooks)")
		}
	})

	for _, laneName := range []string{"prep"} {
		t.Run(laneName+" keeps base MaxRetries and uses failure hooks", func(t *testing.T) {
			spec, ok := byName[laneName]
			if !ok {
				t.Fatalf("missing %s lane spec", laneName)
			}

			got := buildLaneConsumerConfig(spec, 5, baseDLQ, nopLogger{})

			if got.AutoAck {
				t.Error("AutoAck = true, want false")
			}
			if got.PrefetchCount != 5 {
				t.Errorf("PrefetchCount = %d, want 5", got.PrefetchCount)
			}
			if got.DLQ.MaxRetries != baseDLQ.MaxRetries {
				t.Fatalf("%s DLQ.MaxRetries = %d, want %d", laneName, got.DLQ.MaxRetries, baseDLQ.MaxRetries)
			}
			if got.DLQ.DLXRoutingKey != spec.dlxKey {
				t.Errorf("%s DLQ.DLXRoutingKey = %q, want %q", laneName, got.DLQ.DLXRoutingKey, spec.dlxKey)
			}
			if got.IsPermanent == nil || got.OnRetry == nil || got.OnDeadLetter == nil {
				t.Fatalf("expected all consumer hooks attached: %+v", got)
			}
			if got.IsPermanent(errors.New("transient model failure")) {
				t.Errorf("%s IsPermanent(transient) = true, want false (WithFailureHooks)", laneName)
			}
			permErr := fmt.Errorf("%w: bad payload", processor.ErrUnroutableMessage)
			if !got.IsPermanent(permErr) {
				t.Errorf("%s IsPermanent(permanent) = false, want true (WithFailureHooks)", laneName)
			}
		})
	}
}
