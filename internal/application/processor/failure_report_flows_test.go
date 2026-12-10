package processor_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/flow/prep"
	"github.com/EduGoGroup/edugo-worker/internal/flow/review"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// The clients are never reached: an unreadable event stops before any call. A nil
// embedded interface makes any call a panic, which is the assertion.
type untouchedSettings struct{ schoolsettings.Reader }
type untouchedReviewLearning struct{ review.Learning }
type untouchedPrepLearning struct{ prep.Learning }

type reportLog struct {
	mu      sync.Mutex
	reports []m2m.FailureReportRequest
}

func (r *reportLog) Report(_ context.Context, req m2m.FailureReportRequest) (m2m.FailureReportResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, req)
	return m2m.FailureReportResponse{Status: "retrying"}, nil
}

// TestFailureReport_UnreadableEventWithIDThroughRealFlows: the review and prep flows
// return an error only for an unreadable event, and the decorator is the one that tells
// learning. With the real flows behind the real registry, an unreadable event that still
// carries its id reports `data` on both lanes and the error reaches the transport, which
// dead-letters it at once.
func TestFailureReport_UnreadableEventWithIDThroughRealFlows(t *testing.T) {
	log := processor.NewTestLogger()
	eng, err := flow.New(policy.Default(), []flow.Spec{material.Spec(), review.Spec(), prep.Spec()})
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	reviewFlow, err := review.New(review.Config{Engine: eng, Settings: untouchedSettings{},
		Learning: untouchedReviewLearning{}, Lock: time.Hour, Logger: log})
	if err != nil {
		t.Fatalf("review flow: %v", err)
	}
	prepFlow, err := prep.New(prep.Config{Engine: eng, Settings: untouchedSettings{},
		Learning: untouchedPrepLearning{}, Logger: log})
	if err != nil {
		t.Fatalf("prep flow: %v", err)
	}
	registry := processor.NewRegistry(log)
	registry.Register(reviewFlow)
	registry.Register(prepFlow)

	cases := []struct {
		name       string
		body       string
		targetType string
		targetID   string
	}{
		{name: "revisión sin respuestas", targetType: m2m.RescueTargetAttempt, targetID: "att-1",
			body: `{"event_type":"attempt.review_requested","payload":{"attempt_id":"att-1","assessment_id":"a-1","school_id":"s-1"}}`},
		{name: "preparación sin evaluación", targetType: m2m.RescueTargetQuestion, targetID: "q-1",
			body: `{"event_type":"question.prep_requested","payload":{"question_id":"q-1"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := &reportLog{}
			h := processor.NewFailureReportingProcessor(registry, rep, log)

			got := h.Process(context.Background(), []byte(tc.body))
			if !errors.Is(got, processor.ErrMalformedEvent) {
				t.Fatalf("el transporte debe recibir ErrMalformedEvent, salió %v", got)
			}
			if len(rep.reports) != 1 {
				t.Fatalf("esperaba un aviso, hubo %d", len(rep.reports))
			}
			r := rep.reports[0]
			if r.TargetType != tc.targetType || r.TargetID != tc.targetID ||
				r.Kind != m2m.RescueKindFailure || r.CauseClass != m2m.RescueCauseData {
				t.Fatalf("aviso inesperado: %+v", r)
			}
		})
	}
}
