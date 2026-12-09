package material

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

func TestFlow_OnlyMalformedEventReturnsError(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{name: "json invalido", payload: []byte(`{malformed`)},
		{name: "event_type distinto", payload: []byte(`{"event_type":"other.event","payload":{"job_id":"j","material_id":"m","school_id":"s"}}`)},
		{name: "job_id vacio", payload: eventPayload("", "mat-1", "school-1")},
		{name: "material_id vacio", payload: eventPayload("job-1", "", "school-1")},
		{name: "school_id vacio", payload: eventPayload("job-1", "mat-1", "")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			if h.flow.EventType() != events.EventTypeMaterialAssessmentRequested {
				t.Fatalf("EventType = %q", h.flow.EventType())
			}
			err := h.flow.Process(context.Background(), tc.payload)
			if !errors.Is(err, ErrMalformedEvent) {
				t.Fatalf("se esperaba ErrMalformedEvent, got: %v", err)
			}
			if h.settings.callCount() != 0 || h.store.getJobCalls != 0 {
				t.Fatalf("evento malformado no debe tocar settings ni store")
			}
		})
	}
}

func TestFlow_DeliverRechecksJob(t *testing.T) {
	cases := []struct {
		name   string
		reJob  *m2m.PipelineJob
	}{
		{
			name:  "job ya done",
			reJob: &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "done", Phase: 2},
		},
		{
			name:  "assessment_id ya asignado",
			reJob: &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1, AssessmentID: strPtrTest("a-1")},
		},
		{
			name:  "waiting_on presente",
			reJob: &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1, WaitingOn: strPtrTest("service")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			initial := &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
			h.store.candidates = []m2m.CandidateRecord{
				makeCandidateRecord("c1", "ch1", 0, "short_answer", "pregunta valida", nil, "idea 1"),
			}
			h.store.onGetJob = func(_ context.Context, call int, _ *m2m.PipelineJob) (*m2m.PipelineJob, error) {
				if call == 1 {
					cp := *initial
					return &cp, nil
				}
				cp := *tc.reJob
				return &cp, nil
			}

			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("bug 0164: recheck positivo debe devolver nil, got: %v", err)
			}
			if h.store.getJobCalls < 2 {
				t.Fatalf("debía releer el job antes de DeliverJob (getJobCalls=%d)", h.store.getJobCalls)
			}
			if len(h.store.deliverCalls) != 0 {
				t.Fatalf("no debe llamar a DeliverJob si recheck indica cierre/espera: %+v", h.store.deliverCalls)
			}
		})
	}
}

func TestFlow_MessageByJobState(t *testing.T) {
	t.Run("done -> no escribe y nil", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "done", Phase: 2}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if len(h.store.updateCalls) != 0 || len(h.store.parkCalls) != 0 || len(h.store.failCalls) != 0 || len(h.store.deliverCalls) != 0 {
			t.Fatalf("job done no debe escribir nada")
		}
	})

	t.Run("failed -> no escribe y nil", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "failed", Phase: 1}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if len(h.store.updateCalls) != 0 || len(h.store.parkCalls) != 0 || len(h.store.failCalls) != 0 || len(h.store.deliverCalls) != 0 {
			t.Fatalf("job failed no debe escribir nada")
		}
	})

	t.Run("404 borrado -> no escribe y nil", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.getJobErr = fmt.Errorf("%w: pipeline status 404: not found", m2m.ErrLearningPermanent)
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("404 debe devolver nil (ACK): %v", err)
		}
		if len(h.store.updateCalls) != 0 || len(h.store.parkCalls) != 0 || len(h.store.failCalls) != 0 {
			t.Fatalf("job borrado no debe escribir nada")
		}
	})

	t.Run("processing con waiting_on -> toma y entrega", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{
			JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
			WaitingOn: strPtrTest(m2m.WaitingOnService), ReasonCode: strPtrTest("score_relevance_service"),
		}
		h.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1"),
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if len(h.store.updateCalls) == 0 || h.store.updateCalls[0].status != "processing" {
			t.Fatalf("debía tomar el job: %+v", h.store.updateCalls)
		}
		if len(h.store.deliverCalls) != 1 {
			t.Fatalf("debía entregar: %+v", h.store.deliverCalls)
		}
	})

	t.Run("processing sin waiting_on (M2) -> toma y entrega", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 0}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if len(h.store.updateCalls) == 0 || h.store.updateCalls[0].status != "processing" {
			t.Fatalf("M2 debía tomar el job: %+v", h.store.updateCalls)
		}
		if len(h.store.deliverCalls) != 1 {
			t.Fatalf("debía entregar: %+v", h.store.deliverCalls)
		}
	})

	t.Run("pending -> toma y recorre fases 0, 1 y 2", func(t *testing.T) {
		h := newTestHarness(t)
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if len(h.store.updateCalls) == 0 || h.store.updateCalls[0].status != "processing" {
			t.Fatalf("debía tomar el job desde pending: %+v", h.store.updateCalls)
		}
		if h.store.saveChunksCalls != 1 || len(h.store.deliverCalls) != 1 {
			t.Fatalf("debía recorrer fase 0, 1 y 2: saveChunks=%d deliver=%d", h.store.saveChunksCalls, len(h.store.deliverCalls))
		}
	})
}
