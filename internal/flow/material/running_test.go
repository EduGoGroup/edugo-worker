package material

import (
	"context"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

func TestRunning_SameProcessSkipsDuplicate(t *testing.T) {
	shared := NewRunning()
	h := newTestHarness(t, func(_ *testHarness, cfg *Config) {
		cfg.Running = shared
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	h.store.onGetJob = func(_ context.Context, call int, cur *m2m.PipelineJob) (*m2m.PipelineJob, error) {
		if call == 1 {
			close(entered)
			<-release
		}
		cp := *cur
		return &cp, nil
	}

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1"))
	}()

	select {
	case <-entered:
	case <-time.After(200 * time.Millisecond):
		close(release)
		t.Fatal("la primera goroutine no entró a GetJob")
	}
	// Second concurrent delivery of the same job in the same process -> 0 store calls.
	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("duplicado en el mismo proceso debe devolver nil: %v", err)
	}
	if h.store.getJobCalls != 1 {
		t.Fatalf("duplicado no debía tocar store: getJobCalls=%d, quiero 1", h.store.getJobCalls)
	}

	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("primera ejecución falló: %v", err)
	}
	if len(h.store.updateCalls) == 0 || len(h.store.deliverCalls) != 1 {
		t.Fatalf("primera ejecución debía tomar y entregar el job: upd=%d deliver=%d", len(h.store.updateCalls), len(h.store.deliverCalls))
	}

	// After releasing Running, a subsequent message takes the job normally again.
	callsBefore := h.store.getJobCalls
	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("nueva ejecución tras liberar falló: %v", err)
	}
	if h.store.getJobCalls <= callsBefore {
		t.Fatalf("tras Release debía volver a leer el job (antes=%d, ahora=%d)", callsBefore, h.store.getJobCalls)
	}
}

func TestRunning_NewProcessTakesJob(t *testing.T) {
	// Simulates a fresh worker M2 with an empty Running set picking up a processing job without waiting_on.
	h := newTestHarness(t, func(th *testHarness, cfg *Config) {
		cfg.Running = NewRunning()
		th.store.job = &m2m.PipelineJob{
			JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 0,
			ChunkCounts: map[string]int{"pending": 1},
		}
		th.store.pendingChunks = []*m2m.NextChunk{{
			ChunkID: "c1", JobID: "job-1", Seq: 0, ChunkText: "texto c1", Status: "pending",
		}}
	})

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("M2 debía tomar el job: %v", err)
	}
	if len(h.store.updateCalls) == 0 || h.store.updateCalls[0].status != "processing" {
		t.Fatalf("M2 debía emitir take_job (PATCH processing): %+v", h.store.updateCalls)
	}
	if len(h.store.deliverCalls) != 1 {
		t.Fatalf("M2 debía completar y entregar el job: %+v", h.store.deliverCalls)
	}
}
