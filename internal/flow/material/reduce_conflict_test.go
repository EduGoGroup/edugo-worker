package material

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

// scoredPhase1Job seeds a job parked after phase 1 with one scored candidate, so the
// resume path reads the job (GetJob call 1), re-reads it before delivering (call 2) and,
// on a 409 from DeliverJob, reads it once more in handleDeliverConflict (call 3).
func scoredPhase1Job(h *testHarness) {
	h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	h.store.candidates = []m2m.CandidateRecord{
		makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.9), "idea 1"),
	}
}

// getJobErrOnCall makes GetJob fail with err from the given call on.
func getJobErrOnCall(h *testHarness, from int, err error) {
	h.store.onGetJob = func(_ context.Context, call int, cur *m2m.PipelineJob) (*m2m.PipelineJob, error) {
		if call >= from {
			return nil, err
		}
		return cur, nil
	}
}

func TestFlow_Deliver409LogsConflictAndNotDelivered(t *testing.T) {
	t.Run("processing without assessment_id fails with draft_rejected_data", func(t *testing.T) {
		h := newTestHarness(t)
		scoredPhase1Job(h)
		h.store.deliverErr = m2m.ErrPipelineConflict
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("409 en DeliverJob debe devolver nil: %v", err)
		}
		if len(h.store.deliverCalls) != 0 || h.store.deliverAttempts != 1 {
			t.Fatalf("deliverCalls=%d attempts=%d (esperado 0/1)", len(h.store.deliverCalls), h.store.deliverAttempts)
		}
		if len(h.store.failCalls) != 1 || h.store.failCalls[0].phase != 1 ||
			h.store.failCalls[0].reasonCode == nil || *h.store.failCalls[0].reasonCode != "draft_rejected_data" {
			t.Fatalf("debía cerrar failed en phase=1 con draft_rejected_data: %+v", h.store.failCalls)
		}
		if got := h.log.countMsg("fase 2 completa: draft entregado"); got != 0 {
			t.Fatalf("no debía loguear draft entregado tras 409, got %d", got)
		}
	})

	t.Run("already done logs conflict and does not fail", func(t *testing.T) {
		h := newTestHarness(t)
		scoredPhase1Job(h)
		h.store.deliverErr = m2m.ErrPipelineConflict
		h.store.onGetJob = func(_ context.Context, call int, cur *m2m.PipelineJob) (*m2m.PipelineJob, error) {
			if call >= 3 {
				return &m2m.PipelineJob{
					JobID: "job-1", MaterialID: "mat-1", Status: "done", Phase: 2, AssessmentID: strPtrTest("a-other"),
				}, nil
			}
			return cur, nil
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("409 sobre job ya done debe devolver nil: %v", err)
		}
		if len(h.store.deliverCalls) != 0 || h.store.deliverAttempts != 1 || len(h.store.failCalls) != 0 {
			t.Fatalf("deliver=%d attempts=%d fail=%d (esperado 0/1/0)", len(h.store.deliverCalls), h.store.deliverAttempts, len(h.store.failCalls))
		}
		if got := h.log.countMsg("entrega omitida por conflicto de estado (409)"); got != 1 {
			t.Fatalf("log de conflicto 409 = %d, quiero 1", got)
		}
		if got := h.log.countMsg("fase 2 completa: draft entregado"); got != 0 {
			t.Fatalf("no debía loguear draft entregado tras 409, got %d", got)
		}
	})
}

// getJobErrorCase describes how a failing GetJob must settle the job.
type getJobErrorCase struct {
	name       string
	err        error
	wantPark   string // "" means no ParkJob
	wantFail   string // "" means no FailJob
	wantSilent string // Info line expected when nothing is written
}

func getJobErrorCases(silentMsg string) []getJobErrorCase {
	return []getJobErrorCase{
		{name: "service parks deliver_service", err: errors.New("pipeline status 503: unavailable"), wantPark: "deliver_service"},
		{name: "404 writes nothing", err: fmt.Errorf("%w: pipeline status 404: not found", m2m.ErrLearningPermanent), wantSilent: silentMsg},
		{name: "unknown fails draft_rejected_unknown", err: errors.New("opaque failure"), wantFail: "draft_rejected_unknown"},
	}
}

func assertGetJobErrorSettled(t *testing.T, h *testHarness, tc getJobErrorCase) {
	t.Helper()
	if len(h.store.deliverCalls) != 0 {
		t.Fatalf("no debía entregar: %+v", h.store.deliverCalls)
	}
	if tc.wantPark == "" {
		if len(h.store.parkCalls) != 0 {
			t.Fatalf("no debía aparcar: %+v", h.store.parkCalls)
		}
	} else if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 1 || h.store.parkCalls[0].reasonCode != tc.wantPark {
		t.Fatalf("debía aparcar en phase=1 con %s: %+v", tc.wantPark, h.store.parkCalls)
	}
	if tc.wantFail == "" {
		if len(h.store.failCalls) != 0 {
			t.Fatalf("no debía fallar el job: %+v", h.store.failCalls)
		}
	} else if len(h.store.failCalls) != 1 || h.store.failCalls[0].phase != 1 ||
		h.store.failCalls[0].reasonCode == nil || *h.store.failCalls[0].reasonCode != tc.wantFail {
		t.Fatalf("debía fallar en phase=1 con %s: %+v", tc.wantFail, h.store.failCalls)
	}
	if tc.wantSilent != "" {
		if got := h.log.countMsg(tc.wantSilent); got != 1 {
			t.Fatalf("log %q = %d, quiero 1", tc.wantSilent, got)
		}
	}
	if got := h.log.countMsg("entrega omitida por conflicto de estado (409)"); got != 0 {
		t.Fatalf("un GetJob fallido no es un conflicto resuelto, got %d", got)
	}
}

func TestFlow_HandleDeliverConflictGetJobError(t *testing.T) {
	for _, tc := range getJobErrorCases("el job no se puede releer tras el conflicto de entrega (dato), se omite") {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			scoredPhase1Job(h)
			h.store.deliverErr = m2m.ErrPipelineConflict
			getJobErrOnCall(h, 3, tc.err)
			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if h.store.deliverAttempts != 1 || h.store.getJobCalls != 3 {
				t.Fatalf("debía llegar a handleDeliverConflict: attempts=%d getJob=%d", h.store.deliverAttempts, h.store.getJobCalls)
			}
			assertGetJobErrorSettled(t, h, tc)
		})
	}
}

func TestFlow_PreDeliverGetJobError(t *testing.T) {
	for _, tc := range getJobErrorCases("el job no se puede releer antes de entregar (dato), se omite") {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			scoredPhase1Job(h)
			getJobErrOnCall(h, 2, tc.err)
			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if h.store.deliverAttempts != 0 || h.store.getJobCalls != 2 {
				t.Fatalf("no debía intentar entregar: attempts=%d getJob=%d", h.store.deliverAttempts, h.store.getJobCalls)
			}
			assertGetJobErrorSettled(t, h, tc)
		})
	}
}
