package material

import (
	"context"
	"fmt"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

// These tests reach the phase 2 job writes that no other test reaches, so the fakeStore
// phase guard (phase > 1 fails the test) covers every ParkJob and FailJob of reduce.go.

func TestFlow_ReduceServiceErrorParksStepService(t *testing.T) {
	unavailable := fmt.Errorf("pipeline status 503: unavailable")
	cases := []struct {
		name     string
		setup    func(*testHarness)
		wantPark string
	}{
		{
			name: "dedupe list 503 parks embed_service",
			setup: func(h *testHarness) {
				setupPendingChunks(h, "c1")
				h.store.listCandidatesErr = unavailable
			},
			wantPark: "embed_service",
		},
		{
			name: "relevance update 503 parks score_relevance_service",
			setup: func(h *testHarness) {
				h.store.job = parkedPhase2Job("score_relevance_service")
				h.store.candidates = []m2m.CandidateRecord{makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1")}
				h.store.updateCandidatesErr = unavailable
			},
			wantPark: "score_relevance_service",
		},
		{
			name: "quality update 503 parks select_service",
			setup: func(h *testHarness) {
				h.store.job = parkedPhase2Job("select_service")
				h.store.candidates = []m2m.CandidateRecord{
					{ID: "c1", ChunkID: "ch1", ChunkSequence: 0, Payload: []byte(`{}`), Status: "candidate", Score: f64Ptr(0.9)},
				}
				h.store.updateCandidatesErr = unavailable
			},
			wantPark: "select_service",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			tc.setup(h)
			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if len(h.store.failCalls) != 0 || len(h.store.parkCalls) != 1 ||
				h.store.parkCalls[0].phase != 1 || h.store.parkCalls[0].reasonCode != tc.wantPark {
				t.Fatalf("debía aparcar en phase=1 con %s: park=%+v fail=%+v", tc.wantPark, h.store.parkCalls, h.store.failCalls)
			}
		})
	}
}

// cancelOnListStore cancels the message context when the flow reads the candidates, and
// then either fails that read (fail) or serves the candidates as they are.
type cancelOnListStore struct {
	*fakeStore
	cancel context.CancelFunc
	fail   bool
}

func (s *cancelOnListStore) ListCandidates(_ context.Context, _ string) ([]m2m.CandidateRecord, error) {
	s.cancel()
	if s.fail {
		return nil, context.Canceled
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]m2m.CandidateRecord(nil), s.candidates...), nil
}

func TestFlow_ShutdownInPhase2ParksShutdownPhase1(t *testing.T) {
	cases := []struct {
		name  string
		setup func(h *testHarness, cancel context.CancelFunc)
	}{
		{
			name: "list candidates on resume",
			setup: func(h *testHarness, cancel context.CancelFunc) {
				scoredPhase1Job(h)
				h.flow.cfg.Store = &cancelOnListStore{fakeStore: h.store, cancel: cancel, fail: true}
			},
		},
		{
			name: "re-read before delivering",
			setup: func(h *testHarness, cancel context.CancelFunc) {
				scoredPhase1Job(h)
				h.store.onGetJob = func(_ context.Context, call int, cur *m2m.PipelineJob) (*m2m.PipelineJob, error) {
					if call >= 2 {
						cancel()
						return nil, context.Canceled
					}
					return cur, nil
				}
			},
		},
		{
			name: "re-read after a deliver conflict",
			setup: func(h *testHarness, cancel context.CancelFunc) {
				scoredPhase1Job(h)
				h.store.deliverErr = m2m.ErrPipelineConflict
				h.store.onGetJob = func(_ context.Context, call int, cur *m2m.PipelineJob) (*m2m.PipelineJob, error) {
					if call >= 3 {
						cancel()
						return nil, context.Canceled
					}
					return cur, nil
				}
			},
		},
		{
			name: "reduce pass error",
			setup: func(h *testHarness, cancel context.CancelFunc) {
				h.store.job = parkedPhase2Job("score_relevance_service")
				h.store.candidates = []m2m.CandidateRecord{makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1")}
				// The flow's own read succeeds and cancels; the relevance pass, which reads
				// the store directly, then fails with a plain (non-step) error.
				h.flow.cfg.Store = &cancelOnListStore{fakeStore: h.store, cancel: cancel}
				h.store.listCandidatesErr = context.Canceled
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.setup(h, cancel)
			if err := h.flow.Process(ctx, eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("shutdown debe aparcar y devolver nil: %v", err)
			}
			if len(h.store.failCalls) != 0 || len(h.store.deliverCalls) != 0 || len(h.store.parkCalls) != 1 ||
				h.store.parkCalls[0].phase != 1 || h.store.parkCalls[0].reasonCode != "shutdown" {
				t.Fatalf("debía aparcar en phase=1 con shutdown: park=%+v fail=%+v del=%+v",
					h.store.parkCalls, h.store.failCalls, h.store.deliverCalls)
			}
		})
	}
}

func TestFlow_DeliverNoSelectedCandidatesFailsNoSelected(t *testing.T) {
	h := newTestHarness(t)
	scoredPhase1Job(h)
	h.store.deliverErr = fmt.Errorf("%w: learning says none selected", m2m.ErrNoSelectedCandidates)
	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(h.store.parkCalls) != 0 || len(h.store.failCalls) != 1 || h.store.failCalls[0].phase != 1 ||
		h.store.failCalls[0].reasonCode == nil || *h.store.failCalls[0].reasonCode != string(ReasonNoSelected) {
		t.Fatalf("debía fallar en phase=1 con %s: fail=%+v park=%+v", ReasonNoSelected, h.store.failCalls, h.store.parkCalls)
	}
}
