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
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/prep"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/api"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// prepAPIServer is learning and academic for one question of a school with the review
// off: it serves the source and the settings and records the outcome and the reports.
type prepAPIServer struct {
	mu       sync.Mutex
	reports  []map[string]any
	outcomes []map[string]any
	saves    int
}

func newPrepAPIServer(t *testing.T) (*prepAPIServer, *httptest.Server) {
	t.Helper()
	st := &prepAPIServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/prep-source"):
			_ = json.NewEncoder(w).Encode(m2m.PrepSourceResponse{
				QuestionID: "q-1", AssessmentID: "assessment-1", SchoolID: "school-1",
				QuestionType: "open_ended", QuestionText: "¿?", SourceHash: "hash-1", LLMPrepStatus: "pending",
			})
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/internal/schools/") && strings.HasSuffix(p, "/settings"):
			_ = json.NewEncoder(w).Encode(m2m.SchoolSettings{
				SchoolID: "school-1",
				Settings: []m2m.ResolvedSetting{{Key: schoolsettings.KeyReviewMode, Value: schoolsettings.ReviewModeOff, Source: "school"}},
			})
		case r.Method == http.MethodPut && strings.HasSuffix(p, "/prep-status"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			st.mu.Lock()
			st.outcomes = append(st.outcomes, body)
			st.mu.Unlock()
			_, _ = w.Write([]byte(`{"question_id":"q-1","status":"none","applied":true}`))
		case r.Method == http.MethodPut && strings.HasSuffix(p, "/llm-prep"):
			st.mu.Lock()
			st.saves++
			st.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodPost && p == "/api/v1/internal/ai-failures/report":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			st.mu.Lock()
			st.reports = append(st.reports, body)
			st.mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"not_applicable"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return st, srv
}

func prepEventPayload(t *testing.T, questionID string) []byte {
	t.Helper()
	evt := events.QuestionPrepRequestedEvent{EventType: prep.EventType}
	evt.Payload.QuestionID = questionID
	evt.Payload.AssessmentID = "assessment-1"
	evt.Payload.Reason = "created"
	raw, err := json.Marshal(evt)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	return raw
}

// The builder mounts the preparation flow on the engine (HU-WORKER.3): the registry
// routes question.prep_requested to it, its local executor is the generate executor of
// flows.prep.executors (R-113), a school with the review off leaves the question none
// and is reported «no aplica» without calling the model, and a malformed event wraps
// processor.ErrMalformedEvent.
func TestPrepFlowRegistered(t *testing.T) {
	t.Parallel()

	apiState, apiSrv := newPrepAPIServer(t)
	defer apiSrv.Close()
	var generations int
	var genMu sync.Mutex
	ollamaSrv := newSimpleOllamaServer(t, nil, func(string) {
		genMu.Lock()
		generations++
		genMu.Unlock()
	})
	// The prep lane gets an executor of its own, so the test tells it apart from the
	// other lanes' (with the default policy the three share gen_main).
	pol, src := loadOverlayPolicy(t, `{
  "version": 1,
  "environment": "local",
  "calibrated_by": { "executors.gen_prep.output_cap_tokens": "sin corrida" },
  "hosts": { "local": { "warmup": null, "probe": { "enabled": false } } },
  "executors": {
    "gen_prep": {
      "host": "local",
      "class": "generate",
      "model": "gemma4:e2b",
      "output_cap_tokens": {"review_answer":null,"judge_pair":null,"check_criterion":null,"extract_ideas":null,"score_relevance":null,"digest_summary":null,"digest_ideas":null,"propose_multiple_choice":null,"propose_multiple_select":null,"propose_true_false":null,"propose_short_answer":null,"propose_open_ended":null,"verify_candidate":null,"prepare_question":null,"generate_assessment":null}
    }
  },
  "flows": { "prep": { "executors": { "generate": "gen_prep" } } }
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

	if !slices.Contains(res.ProcessorRegistry.RegisteredTypes(), prep.EventType) {
		t.Fatalf("expected %q in RegisteredTypes(), got %v", prep.EventType, res.ProcessorRegistry.RegisteredTypes())
	}

	// Without the paid API configured only the local executor exists, and it is the
	// lane's generate executor with its host's translator.
	executors, err := b.prepExecutors()
	if err != nil {
		t.Fatalf("prepExecutors: %v", err)
	}
	local, ok := executors[schoolsettings.ReviewModeLocal]
	if !ok || len(executors) != 1 || local.Provider == nil || local.Cause == nil {
		t.Fatalf("executors = %+v, want only a complete local one", executors)
	}
	lane, err := b.Lane("prep")
	if err != nil {
		t.Fatalf("Lane(prep): %v", err)
	}
	materialLane, err := b.Lane("material")
	if err != nil {
		t.Fatalf("Lane(material): %v", err)
	}
	if lane.Generate == materialLane.Generate {
		t.Fatal("the overlay must give the prep lane an executor of its own")
	}
	if local.Provider != llm.LLMProvider(lane.Generate) {
		t.Fatalf("the local provider must be the generate executor of flows.prep.executors")
	}

	// With the paid API configured the api mode gets its own executor: the paid
	// provider with its translator, and the local one stays the lane's.
	b.apiProvider = lane.Generate // any provider stands in for the paid one
	withAPI, err := b.prepExecutors()
	b.apiProvider = nil
	if err != nil {
		t.Fatalf("prepExecutors with the API: %v", err)
	}
	paid, ok := withAPI[schoolsettings.ReviewModeAPI]
	if !ok || len(withAPI) != 2 || paid.Provider == nil || paid.Cause == nil {
		t.Fatalf("executors with the API = %+v, want local and api", withAPI)
	}
	if got := paid.Cause.Cause(context.Background(), &api.StatusError{Code: 400, Msg: "x"}); got != flow.CauseData {
		t.Fatalf("the api executor must carry the paid provider's translator, got cause %q", got)
	}

	if err := res.ProcessorRegistry.Process(context.Background(), prepEventPayload(t, "q-1")); err != nil {
		t.Fatalf("Process with the review off: %v", err)
	}
	apiState.mu.Lock()
	reports, outcomes, saves := apiState.reports, apiState.outcomes, apiState.saves
	apiState.mu.Unlock()
	if len(outcomes) != 1 || outcomes[0]["status"] != m2m.PrepStatusNone || outcomes[0]["source_hash"] != "hash-1" {
		t.Fatalf("expected one none outcome with the read hash, got %v", outcomes)
	}
	if len(reports) != 1 || reports[0]["kind"] != m2m.RescueKindNotApplicable || reports[0]["target_id"] != "q-1" ||
		reports[0]["target_type"] != m2m.RescueTargetQuestion {
		t.Fatalf("expected one not_applicable report over the question, got %v", reports)
	}
	genMu.Lock()
	defer genMu.Unlock()
	if generations != 0 || saves != 0 {
		t.Fatalf("the review off must not call the model nor save: generations=%d saves=%d", generations, saves)
	}

	if err := res.ProcessorRegistry.Process(context.Background(), prepEventPayload(t, "")); !errors.Is(err, processor.ErrMalformedEvent) ||
		!errors.Is(err, prep.ErrMalformedPrepEvent) {
		t.Fatalf("expected ErrMalformedPrepEvent from dispatched flow, got: %v", err)
	}
}

// Without executors or engine the builder refuses to mount the flow.
func TestPrepFlow_RequiresExecutorsAndEngine(t *testing.T) {
	t.Parallel()
	b := &ResourceBuilder{}
	if _, err := b.prepExecutors(); err == nil {
		t.Fatal("without executors the prep flow cannot be mounted")
	}
	if err := b.registerPrepFlow(); err == nil {
		t.Fatal("without the engine the prep flow cannot be registered")
	}
}
