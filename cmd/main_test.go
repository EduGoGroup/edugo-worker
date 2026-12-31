package main

import (
	"errors"
	"io"
	"testing"

	"github.com/EduGoGroup/edugo-shared/logger"
	rabbit "github.com/EduGoGroup/edugo-shared/messaging/rabbit"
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

func TestDefaultLaneSpecs_UsesSharedLanes(t *testing.T) {
	t.Parallel()

	t.Run("matches EduGoLanes and keeps consumer names", func(t *testing.T) {
		sharedByName := make(map[string]rabbit.Lane, len(rabbit.EduGoLanes()))
		for _, lane := range rabbit.EduGoLanes() {
			sharedByName[lane.Name] = lane
		}

		specs, err := defaultLaneSpecs(rabbit.EduGoLanes())
		if err != nil {
			t.Fatalf("defaultLaneSpecs() unexpected error: %v", err)
		}
		if len(specs) != 3 {
			t.Fatalf("len(specs) = %d, want 3 (review, prep, material)", len(specs))
		}

		wantConsumers := map[string]string{
			"review":   "edugo-worker",
			"prep":     "edugo-worker-prep",
			"material": "edugo-worker-material",
		}
		for _, spec := range specs {
			wantConsumer, ok := wantConsumers[spec.name]
			if !ok {
				t.Fatalf("unexpected lane %q in worker specs", spec.name)
			}
			sharedLane, ok := sharedByName[spec.name]
			if !ok {
				t.Fatalf("lane %q missing from rabbit.EduGoLanes()", spec.name)
			}
			if spec.consumerName != wantConsumer {
				t.Errorf("%s consumerName = %q, want %q", spec.name, spec.consumerName, wantConsumer)
			}
			if spec.queue != sharedLane.Queue {
				t.Errorf("%s queue = %q, want %q", spec.name, spec.queue, sharedLane.Queue)
			}
			if spec.dlxExchange != sharedLane.DeadLetterExchange {
				t.Errorf("%s dlxExchange = %q, want %q", spec.name, spec.dlxExchange, sharedLane.DeadLetterExchange)
			}
			if spec.dlxKey != sharedLane.DeadLetterQueue {
				t.Errorf("%s dlxKey = %q, want %q", spec.name, spec.dlxKey, sharedLane.DeadLetterQueue)
			}
		}
	})

	t.Run("derives queue and dead-letter fields directly from the provided lane list", func(t *testing.T) {
		custom := []rabbit.Lane{
			{Name: "review", Queue: "q.custom.review", DeadLetterExchange: "dlx.custom", DeadLetterQueue: "q.custom.review.dlq"},
			{Name: "prep", Queue: "q.custom.prep", DeadLetterExchange: "dlx.custom", DeadLetterQueue: "q.custom.prep.dlq"},
			{Name: "material", Queue: "q.custom.material", DeadLetterExchange: "dlx.custom", DeadLetterQueue: "q.custom.material.dlq"},
		}
		specs, err := defaultLaneSpecs(custom)
		if err != nil {
			t.Fatalf("defaultLaneSpecs(custom) unexpected error: %v", err)
		}
		byName := make(map[string]laneSpec, len(specs))
		for _, s := range specs {
			byName[s.name] = s
		}
		for _, want := range custom {
			got := byName[want.Name]
			if got.queue != want.Queue || got.dlxExchange != want.DeadLetterExchange || got.dlxKey != want.DeadLetterQueue {
				t.Errorf("lane %q = %+v, want queue=%q dlxExchange=%q dlxKey=%q",
					want.Name, got, want.Queue, want.DeadLetterExchange, want.DeadLetterQueue)
			}
		}
	})

	t.Run("errors when a required lane is missing from the list", func(t *testing.T) {
		incomplete := []rabbit.Lane{
			{Name: "review", Queue: "q.r", DeadLetterExchange: "dlx", DeadLetterQueue: "q.r.dlq"},
		}
		if _, err := defaultLaneSpecs(incomplete); err == nil {
			t.Fatal("defaultLaneSpecs(incomplete) = nil, want error")
		}
	})
}

func TestBuildLaneConsumerConfig(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{}
	baseDLQ := cfg.GetDeadLetterConfigWithDefaults().ToShared()
	if baseDLQ.MaxRetries != 0 || !baseDLQ.Enabled {
		t.Fatalf("base DLQ = %+v, want enabled and MaxRetries 0", baseDLQ)
	}

	specs, err := defaultLaneSpecs(rabbit.EduGoLanes())
	if err != nil {
		t.Fatalf("defaultLaneSpecs() unexpected error: %v", err)
	}
	byName := make(map[string]laneSpec, len(specs))
	for _, s := range specs {
		byName[s.name] = s
	}

	t.Run("review disables transport retries and uses transport hooks (HU-WORKER.2)", func(t *testing.T) {
		spec := byName["review"]
		got := buildLaneConsumerConfig(spec, 5, baseDLQ, nopLogger{})
		if got.Name != "edugo-worker" {
			t.Errorf("Name = %q, want %q", got.Name, "edugo-worker")
		}
		if got.DLQ.MaxRetries != 0 || !got.DLQ.Enabled || got.DLQ.DLXExchange != spec.dlxExchange || got.DLQ.DLXRoutingKey != spec.dlxKey {
			t.Fatalf("review DLQ = %+v, want enabled, MaxRetries 0, DLXExchange %q and DLXRoutingKey %q",
				got.DLQ, spec.dlxExchange, spec.dlxKey)
		}
		if baseDLQ.DLXExchange != "" || baseDLQ.DLXRoutingKey != "" {
			t.Errorf("baseDLQ was mutated: %+v", baseDLQ)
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
		if got.DLQ.MaxRetries != 0 || !got.DLQ.Enabled {
			t.Fatalf("material DLQ = %+v, want enabled and MaxRetries 0", got.DLQ)
		}
		if got.DLQ.DLXExchange != spec.dlxExchange {
			t.Errorf("material DLQ.DLXExchange = %q, want %q", got.DLQ.DLXExchange, spec.dlxExchange)
		}
		if got.DLQ.DLXRoutingKey != spec.dlxKey {
			t.Errorf("material DLQ.DLXRoutingKey = %q, want %q", got.DLQ.DLXRoutingKey, spec.dlxKey)
		}
		if baseDLQ.DLXExchange != "" || baseDLQ.DLXRoutingKey != "" {
			t.Errorf("baseDLQ was mutated: %+v", baseDLQ)
		}
		if got.IsPermanent == nil || got.OnRetry != nil || got.OnDeadLetter == nil {
			t.Fatalf("expected the transport hooks and no retry hook: %+v", got)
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

	t.Run("prep disables transport retries and uses transport hooks (HU-WORKER.3)", func(t *testing.T) {
		spec, ok := byName["prep"]
		if !ok {
			t.Fatal("missing prep lane spec")
		}

		got := buildLaneConsumerConfig(spec, 5, baseDLQ, nopLogger{})

		if got.Name != "edugo-worker-prep" || got.AutoAck || got.PrefetchCount != 5 {
			t.Errorf("prep consumer = %+v, want its own name, manual ack and the prefetch", got)
		}
		if got.DLQ.MaxRetries != 0 || !got.DLQ.Enabled || got.DLQ.DLXExchange != spec.dlxExchange || got.DLQ.DLXRoutingKey != spec.dlxKey {
			t.Fatalf("prep DLQ = %+v, want enabled, MaxRetries 0, DLXExchange %q and DLXRoutingKey %q",
				got.DLQ, spec.dlxExchange, spec.dlxKey)
		}
		if baseDLQ.DLXExchange != "" || baseDLQ.DLXRoutingKey != "" {
			t.Errorf("baseDLQ was mutated: %+v", baseDLQ)
		}
		if got.IsPermanent == nil || got.OnRetry != nil || got.OnDeadLetter == nil {
			t.Fatalf("expected the transport hooks and no retry hook: %+v", got)
		}
		if got.IsPermanent(nil) {
			t.Error("IsPermanent(nil) = true, want false")
		}
		if !got.IsPermanent(errors.New("transient model failure")) {
			t.Error("prep IsPermanent(transient) = false, want true (WithTransportHooks)")
		}
	})
}
