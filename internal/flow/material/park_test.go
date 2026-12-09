package material

import (
	"context"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

func TestFlow_HeartbeatStopsBeforePark(t *testing.T) {
	var heartbeats atomic.Int32
	var parkStarted atomic.Bool
	var beatsAfterPark atomic.Int32
	twoBeats := make(chan struct{})

	h := newTestHarness(t, func(th *testHarness, cfg *Config) {
		cfg.HeartbeatInterval = 5 * time.Millisecond
		setupPendingChunks(th, "c1")
	})

	h.store.onUpdate = func(_ context.Context, _ int, status string, phase int16) error {
		if status == "processing" && phase == 0 {
			if parkStarted.Load() {
				beatsAfterPark.Add(1)
			} else if heartbeats.Add(1) == 2 {
				select {
				case <-twoBeats:
				default:
					close(twoBeats)
				}
			}
		}
		return nil
	}
	h.store.onPark = func(_ context.Context, _ int16, _ string) error {
		parkStarted.Store(true)
		return nil
	}
	h.provider.digestFn = func(ctx context.Context, _ int, _ llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		select {
		case <-twoBeats:
		case <-time.After(time.Second):
			return nil, fmt.Errorf("timeout esperando latidos")
		}
		return nil, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process debía devolver nil al aparcar: %v", err)
	}
	time.Sleep(25 * time.Millisecond)

	if len(h.store.parkCalls) != 1 {
		t.Fatalf("debía llamar ParkJob una vez, got %d", len(h.store.parkCalls))
	}
	if beatsAfterPark.Load() != 0 {
		t.Fatalf("no debe emitir latidos tras iniciar ParkJob, hubo %d", beatsAfterPark.Load())
	}
}

func TestFlow_ShutdownParksWithDetachedContext(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1")

	ctx, cancel := context.WithCancel(context.Background())
	h.provider.digestFn = func(callCtx context.Context, _ int, _ llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		cancel()
		return nil, callCtx.Err()
	}

	if err := h.flow.Process(ctx, eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("shutdown debe aparcar y devolver nil: %v", err)
	}
	if len(h.provider.digestCalls) != 1 {
		t.Fatalf("shutdown no debe reintentar ni gastar intentos, calls=%d", len(h.provider.digestCalls))
	}
	if len(h.store.parkCalls) != 1 {
		t.Fatalf("debía llamar ParkJob una vez, got %d", len(h.store.parkCalls))
	}
	pc := h.store.parkCalls[0]
	if pc.reasonCode != "shutdown" {
		t.Fatalf("reason_code = %q, quiero shutdown", pc.reasonCode)
	}
	if pc.ctxErr != nil {
		t.Fatalf("ParkJob debe recibir contexto desacoplado (no cancelado), ctx.Err()=%v", pc.ctxErr)
	}
}

func TestFlow_ParkNoticeFailsStillReturnsNil(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1")
	h.provider.digestFn = func(_ context.Context, _ int, _ llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		return nil, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
	}
	h.store.parkErr = fmt.Errorf("pipeline returned status 503: unavailable")

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("aunque falle el aviso ParkJob (503), Process debe devolver nil: %v", err)
	}
	if len(h.store.parkCalls) != 1 {
		t.Fatalf("debía intentar ParkJob una vez, got %d", len(h.store.parkCalls))
	}
	if len(h.log.entries) == 0 {
		t.Fatal("debía loguear el fallo del aviso ParkJob")
	}
}
