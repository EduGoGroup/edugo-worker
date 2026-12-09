package material

import (
	"context"
	"fmt"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

func TestFlow_ResolvePhase2ListCandidates503PreservesParkReason(t *testing.T) {
	t.Run("embed_service preserved on 503 then resumes full phase 2", func(t *testing.T) {
		h1 := newTestHarness(t)
		h1.store.job = parkedPhase2Job("embed_service")
		h1.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1"),
			makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", nil, "idea 2"),
		}
		h1.store.listCandidatesErr = fmt.Errorf("pipeline status 503: unavailable")
		if err := h1.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if len(h1.store.parkCalls) != 1 || h1.store.parkCalls[0].phase != 1 || h1.store.parkCalls[0].reasonCode != "embed_service" {
			t.Fatalf("debía preservar embed_service en phase=1: %+v", h1.store.parkCalls)
		}

		h1.store.listCandidatesErr = nil
		h2 := newTestHarness(t, func(th *testHarness, cfg *Config) { th.store, cfg.Store = h1.store, h1.store })
		if err := h2.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if h2.embedder.calls != 1 || h2.rel.calls != 2 || len(h1.store.failCalls) != 0 || len(h1.store.deliverCalls) != 1 {
			t.Fatalf("reanudar tras 503 debía correr dedupe+relevance+select+deliver: emb=%d rel=%d fail=%+v del=%+v",
				h2.embedder.calls, h2.rel.calls, h1.store.failCalls, h1.store.deliverCalls)
		}
	})

	// A reason that is not a phase 2 step (already shutdown, none after "Reintentar", or
	// stale_no_heartbeat from the sweep) parks with shutdown on a 503: the resume then
	// follows the candidate trail, which is the conservative choice.
	for _, tc := range []struct {
		name   string
		reason *string
	}{
		{name: "shutdown", reason: strPtrTest("shutdown")},
		{name: "nil reason after retry", reason: nil},
		{name: "stale_no_heartbeat", reason: strPtrTest("stale_no_heartbeat")},
	} {
		t.Run(tc.name+" parks shutdown on 503", func(t *testing.T) {
			h := newTestHarness(t)
			h.store.job = &m2m.PipelineJob{
				JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
				ReasonCode: tc.reason,
			}
			h.store.listCandidatesErr = fmt.Errorf("pipeline status 503: unavailable")
			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 1 || h.store.parkCalls[0].reasonCode != "shutdown" {
				t.Fatalf("debía aparcar con shutdown en phase=1: %+v", h.store.parkCalls)
			}
		})
	}
}

// The tally is seeded from chunks_degraded when the job is taken; a stale re-read before
// delivering that reports fewer degraded chunks must not clear it.
func TestFlow_TallySeedSurvivesStalePreDeliverRead(t *testing.T) {
	h := newTestHarness(t)
	h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	h.store.candidates = []m2m.CandidateRecord{makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.9), "idea 1")}
	h.store.onGetJob = func(_ context.Context, call int, _ *m2m.PipelineJob) (*m2m.PipelineJob, error) {
		degraded := 1
		if call >= 2 {
			degraded = 0
		}
		return &m2m.PipelineJob{
			JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
			ChunkCounts: map[string]int{"done": 1}, ChunksDegraded: degraded,
		}, nil
	}
	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if h.store.getJobCalls != 2 || h.rel.calls != 0 {
		t.Fatalf("debía leer el job dos veces sin puntuar nada: getJob=%d rel=%d", h.store.getJobCalls, h.rel.calls)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome == nil || *h.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded {
		t.Fatalf("el chunk degradado visto al tomar el job debía entregar outcome=degraded: %+v", h.store.deliverCalls)
	}
}
