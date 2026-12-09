package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/flow/review"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// reviewAPIServer answers the school's settings with llm.review.mode=off and records the
// rescue reports it receives.
type reviewAPIServer struct {
	mu      sync.Mutex
	reports []map[string]any
	claims  int
}

func newReviewAPIServer(t *testing.T) (*reviewAPIServer, *httptest.Server) {
	t.Helper()
	st := &reviewAPIServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/internal/schools/") && strings.HasSuffix(p, "/settings"):
			_ = json.NewEncoder(w).Encode(m2m.SchoolSettings{
				SchoolID: "school-1",
				Settings: []m2m.ResolvedSetting{{Key: schoolsettings.KeyReviewMode, Value: schoolsettings.ReviewModeOff, Source: "school"}},
			})
		case r.Method == http.MethodPost && p == "/api/v1/internal/ai-failures/report":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			st.mu.Lock()
			st.reports = append(st.reports, body)
			st.mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"not_applicable"}`))
		case strings.HasSuffix(p, "/claim"):
			st.mu.Lock()
			st.claims++
			st.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return st, srv
}

func reviewEventPayload(t *testing.T, attemptID string) []byte {
	t.Helper()
	evt := events.AttemptReviewRequestedEvent{EventType: review.EventType}
	evt.Payload.AttemptID = attemptID
	evt.Payload.AssessmentID = "assessment-1"
	evt.Payload.SchoolID = "school-1"
	evt.Payload.Answers = []events.AttemptReviewAnswerRef{{AnswerID: "a1", QuestionType: "open_ended"}}
	raw, err := json.Marshal(evt)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	return raw
}

// The builder mounts the review flow on the engine (HU-WORKER.2): the registry routes
// attempt.review_requested to it, a school with the review off is reported «no aplica»
// without claiming, and a malformed event wraps processor.ErrMalformedEvent.
func TestReviewFlowRegistered(t *testing.T) {
	t.Parallel()

	apiState, apiSrv := newReviewAPIServer(t)
	defer apiSrv.Close()
	ollamaSrv := newSimpleOllamaServer(t, nil, nil)
	pol, src := loadOverlayPolicy(t, `{
  "version": 1,
  "environment": "local",
  "hosts": { "local": { "warmup": null, "probe": { "enabled": false } } }
}`)

	cfg := &config.Config{
		Logging:     config.LoggingConfig{Level: "info"},
		APIAcademic: config.APIAcademicConfig{BaseURL: apiSrv.URL, Timeout: 5 * time.Second},
		APILearning: config.APILearningConfig{BaseURL: apiSrv.URL, Timeout: 5 * time.Second},
		ServiceJWT:  config.ServiceJWTConfig{Secret: "test-secret", Issuer: "worker", Audience: "edugo-api-academic"}, // edugo:not-a-secret
		LLM:         config.LLMConfig{Hosts: map[string]config.LLMHostConfig{"local": {BaseURL: ollamaSrv.URL}}},
	}

	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = &lineLogger{}
	res, cleanup, err := b.
		WithPolicy(pol, src).
		WithM2MClients().
		WithInfrastructure().
		WithExecutors().
		WithProcessors().
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer func() { _ = cleanup() }()

	if !slices.Contains(res.ProcessorRegistry.RegisteredTypes(), review.EventType) {
		t.Fatalf("expected %q in RegisteredTypes(), got %v", review.EventType, res.ProcessorRegistry.RegisteredTypes())
	}

	// Without the paid API configured only the local executor exists.
	executors, err := b.reviewExecutors()
	if err != nil {
		t.Fatalf("reviewExecutors: %v", err)
	}
	if _, ok := executors[schoolsettings.ReviewModeLocal]; !ok || len(executors) != 1 {
		t.Fatalf("executors = %v, want only local", executors)
	}
	if ex := executors[schoolsettings.ReviewModeLocal]; ex.Provider == nil || ex.Cause == nil || ex.Turns == nil || ex.Preload == nil {
		t.Fatalf("local executor incomplete: %+v", ex)
	}

	if err := res.ProcessorRegistry.Process(context.Background(), reviewEventPayload(t, "att-1")); err != nil {
		t.Fatalf("Process with the review off: %v", err)
	}
	apiState.mu.Lock()
	reports, claims := apiState.reports, apiState.claims
	apiState.mu.Unlock()
	if len(reports) != 1 || reports[0]["kind"] != m2m.RescueKindNotApplicable || reports[0]["target_id"] != "att-1" || claims != 0 {
		t.Fatalf("expected one not_applicable report and no claim, got reports=%v claims=%d", reports, claims)
	}

	if err := res.ProcessorRegistry.Process(context.Background(), reviewEventPayload(t, "")); !errors.Is(err, processor.ErrMalformedEvent) {
		t.Fatalf("expected ErrMalformedEvent from dispatched flow, got: %v", err)
	}
}
