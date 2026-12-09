package material

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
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
		time.Sleep(30 * time.Millisecond)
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

	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 0 || h.store.parkCalls[0].reasonCode != "digest_chunk_service" {
		t.Fatalf("debía llamar ParkJob una vez en phase 0 con digest_chunk_service, got %+v", h.store.parkCalls)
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
	if pc.phase != 0 || pc.reasonCode != "shutdown" {
		t.Fatalf("park = %+v, quiero phase=0 reason_code=shutdown", pc)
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
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 0 {
		t.Fatalf("debía intentar ParkJob una vez en phase 0, got %+v", h.store.parkCalls)
	}
	if got := h.log.countMsg("no se pudo registrar el aparcado del job (se ignora)"); got != 1 {
		t.Fatalf("debía loguear el fallo del aviso ParkJob una vez, got %d", got)
	}
}

// The ollama client's HTTP timeout does not count the wait for an inference turn: a
// turn wait of 3x that timeout still ends in one summary call, no isolated chunk and a
// clean delivery. It does not guard that the material rows carry no step timeout (it
// stays green with one on digest_chunk); that policy shape is guarded by
// TestEngine_BuildsWithMaterialSpec in internal/bootstrap.
func TestFlow_TurnWaitExceedingHTTPTimeoutSpendsZeroAttempts(t *testing.T) {
	srvMock := &mockOllamaServer{seen: map[string]int{}}
	srv := httptest.NewServer(srvMock.handler(t))
	defer srv.Close()

	var maxWait atomic.Int64
	lim := inferencecap.New("local", 1, func(w inferencecap.Wait) {
		for {
			cur := maxWait.Load()
			if int64(w.Duration) <= cur || maxWait.CompareAndSwap(cur, int64(w.Duration)) {
				return
			}
		}
	})
	release, err := lim.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer release()

	const httpTimeout = 40 * time.Millisecond
	const holdDuration = 120 * time.Millisecond
	var releaseOnce sync.Once
	lim.OnQueueChange(func(waiting int) {
		if waiting == 1 {
			releaseOnce.Do(func() {
				go func() {
					time.Sleep(holdDuration)
					release()
				}()
			})
		}
	})

	gen, _ := policy.Default().Assigned("material", policy.ClassGenerate)
	prov := ollama.New(ollama.Config{
		BaseURL:    srv.URL,
		Model:      "fake",
		Timeout:    httpTimeout,
		Limiter:    lim,
		OutputCaps: gen.OutputCaps,
	})

	h := newTestHarness(t, func(th *testHarness, cfg *Config) {
		cfg.Provider = prov
		setupPendingChunks(th, "c1")
	})

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if got := time.Duration(maxWait.Load()); got < 100*time.Millisecond {
		t.Fatalf("la espera de turno debía superar 3x el timeout HTTP (%v), waited=%v", httpTimeout, got)
	}
	if got := len(srvMock.ofKind("summary")); got != 1 {
		t.Fatalf("summary calls = %d, quiero 1 (0 intentos quemados durante la espera)", got)
	}
	if len(h.store.parkCalls) != 0 {
		t.Fatalf("no debía aparcar: %+v", h.store.parkCalls)
	}
	if len(h.store.failedChunks) != 0 {
		t.Fatalf("no debía aislar chunks: %+v", h.store.failedChunks)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome != nil {
		t.Fatalf("debía entregar limpio: %+v", h.store.deliverCalls)
	}
}
