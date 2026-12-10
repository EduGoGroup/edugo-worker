package prep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/flow/review"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// --- log ---

type logEntry struct {
	level  string
	msg    string
	fields map[string]any
}

// recLog keeps every line with its fields.
type recLog struct {
	mu      *sync.Mutex
	entries *[]logEntry
}

func newRecLog() recLog { return recLog{mu: &sync.Mutex{}, entries: &[]logEntry{}} }

func (l recLog) add(level, msg string, kv []any) {
	fields := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		fields[fmt.Sprint(kv[i])] = kv[i+1]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	*l.entries = append(*l.entries, logEntry{level: level, msg: msg, fields: fields})
}

func (l recLog) Debug(msg string, kv ...any) { l.add("debug", msg, kv) }
func (l recLog) Info(msg string, kv ...any)  { l.add("info", msg, kv) }
func (l recLog) Warn(msg string, kv ...any)  { l.add("warn", msg, kv) }
func (l recLog) Error(msg string, kv ...any) { l.add("error", msg, kv) }
func (l recLog) Fatal(msg string, kv ...any) { l.add("fatal", msg, kv) }
func (l recLog) Sync() error                 { return nil }
func (l recLog) With(_ ...any) logger.Logger { return l }

func (l recLog) byMsg(msg string) []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logEntry
	for _, e := range *l.entries {
		if e.msg == msg {
			out = append(out, e)
		}
	}
	return out
}

// --- model ---

// fakeModel answers PrepareQuestion from a script (the last reply repeats) and keeps
// the temperature of every call.
type fakeModel struct {
	mu     sync.Mutex
	script []prepReply
	temps  []*float64
	reqs   []llm.PrepRequest
	onCall func(n int)
}

func newFakeModel(script ...prepReply) *fakeModel { return &fakeModel{script: script} }

func (m *fakeModel) PrepareQuestion(_ context.Context, req llm.PrepRequest) (json.RawMessage, error) {
	m.mu.Lock()
	i := len(m.temps)
	m.temps = append(m.temps, req.Temperature)
	m.reqs = append(m.reqs, req)
	hook := m.onCall
	m.mu.Unlock()
	if hook != nil {
		hook(i + 1)
	}
	if len(m.script) == 0 {
		return json.RawMessage(validOpenPrep), nil
	}
	if i >= len(m.script) {
		i = len(m.script) - 1
	}
	if r := m.script[i]; r.err != nil {
		return nil, r.err
	}
	return json.RawMessage(m.script[i].raw), nil
}

// tempsText renders the temperature of each call: "nil" is the provider's own.
func (m *fakeModel) tempsText() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.temps))
	for i, v := range m.temps {
		if v == nil {
			out[i] = "nil"
		} else {
			out[i] = fmt.Sprintf("%.1f", *v)
		}
	}
	return out
}

func (m *fakeModel) GenerateAssessment(context.Context, llm.MaterialInput, llm.GenerationParams) (json.RawMessage, error) {
	return nil, errors.New("not used")
}
func (m *fakeModel) ReviewAnswer(context.Context, llm.ReviewRequest) (llm.ReviewResult, error) {
	return llm.ReviewResult{}, errors.New("not used")
}
func (m *fakeModel) JudgePairEquivalence(context.Context, llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	return llm.ReviewResult{}, errors.New("not used")
}
func (m *fakeModel) CheckCriterion(context.Context, llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	return llm.ReviewResult{}, errors.New("not used")
}
func (m *fakeModel) ExtractIdeas(context.Context, llm.ExtractIdeasRequest) ([]string, error) {
	return nil, errors.New("not used")
}
func (m *fakeModel) DigestChunk(context.Context, llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
	return nil, errors.New("not used")
}
func (m *fakeModel) ProposeQuestions(context.Context, llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
	return nil, errors.New("not used")
}
func (m *fakeModel) VerifyCandidate(context.Context, llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
	return "", errors.New("not used")
}
func (m *fakeModel) Name() string { return "fake" }

// Errors the doubles can return, shaped like the real adapters'.
var (
	// errBrokenJSON is what a provider returns for an output without a JSON object
	// (prepare_question_test.go and api_test.go pin that on the real providers).
	errBrokenJSON = fmt.Errorf("%w: no se encontró objeto JSON en la respuesta del modelo", llm.ErrLLMQuality)
	errCapped     = fmt.Errorf("%w: sin tope explícito", ollama.ErrOutputCapped)
	errTimedOut   = fmt.Errorf("ollama request failed: %w", context.DeadlineExceeded)
	errUntracked  = errors.New("algo que nadie tradujo")
	errRefused    = fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)

	errLearning503 = errors.New("learning returned status 503: caído")
	errLearning422 = fmt.Errorf("%w: learning returned status 422: no", m2m.ErrLearningPermanent)
	errLearning404 = fmt.Errorf("%w: learning returned status 404: no existe", m2m.ErrLearningPermanent)
)

// --- learning ---

// Row states of «lo fallado» in learning.
const (
	rowNone     = ""
	rowRetrying = "retrying"
	rowFailed   = "failed"
)

// fakeLearning is learning in memory for one question: its preparation status, its
// artifact and its row in «lo fallado». Report applies learning's real rule
// (internal/core/domain/ai_failure.go): without a row, service opens it retrying and
// data opens it failed; a retrying row turns failed on data; a failed row stays failed.
type fakeLearning struct {
	mu         sync.Mutex
	source     m2m.PrepSourceResponse
	sourceErr  error
	status     string
	saved      []m2m.SavePrepRequest
	saveErr    error
	outcomes   []m2m.SetPrepStatusRequest
	outcomeErr map[string]error // by requested status
	row        string
	reports    []m2m.FailureReportRequest
	reportErr  error
	events     []string
}

func newFakeLearning(src m2m.PrepSourceResponse) *fakeLearning {
	return &fakeLearning{source: src, status: src.LLMPrepStatus, outcomeErr: map[string]error{}}
}

func (l *fakeLearning) GetPrepSource(context.Context, string) (m2m.PrepSourceResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, "source")
	if l.sourceErr != nil {
		return m2m.PrepSourceResponse{}, l.sourceErr
	}
	return l.source, nil
}

func (l *fakeLearning) SavePrep(_ context.Context, _ string, req m2m.SavePrepRequest) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, "save")
	if l.saveErr != nil {
		return l.saveErr
	}
	l.saved = append(l.saved, req)
	l.status = m2m.PrepStatusReady
	return nil
}

func (l *fakeLearning) SetPrepOutcome(_ context.Context, id string, req m2m.SetPrepStatusRequest) (m2m.SetPrepStatusResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, "outcome:"+req.Status)
	if err := l.outcomeErr[req.Status]; err != nil {
		return m2m.SetPrepStatusResponse{}, err
	}
	l.outcomes = append(l.outcomes, req)
	l.status = req.Status
	return m2m.SetPrepStatusResponse{QuestionID: id, Status: req.Status, Applied: true}, nil
}

func (l *fakeLearning) Report(_ context.Context, req m2m.FailureReportRequest) (m2m.FailureReportResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, "report:"+req.Kind+":"+req.CauseClass)
	if l.reportErr != nil {
		return m2m.FailureReportResponse{}, l.reportErr
	}
	l.reports = append(l.reports, req)
	if req.Kind == m2m.RescueKindNotApplicable {
		return m2m.FailureReportResponse{Status: "not_applicable"}, nil
	}
	switch {
	case l.row == rowFailed:
	case req.CauseClass == m2m.RescueCauseService:
		l.row = rowRetrying
	default:
		l.row = rowFailed
	}
	return m2m.FailureReportResponse{Status: l.row}, nil
}

func (l *fakeLearning) snapshot() (status, row string, reports []m2m.FailureReportRequest, events []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status, l.row, append([]m2m.FailureReportRequest(nil), l.reports...), append([]string(nil), l.events...)
}

// --- settings ---

type fakeSettings struct {
	mode string
	err  error
}

func (s fakeSettings) GetSettings(context.Context, string) (m2m.SchoolSettings, error) {
	if s.err != nil {
		return m2m.SchoolSettings{}, s.err
	}
	out := m2m.SchoolSettings{SchoolID: "school-1"}
	if s.mode != "" {
		out.Settings = []m2m.ResolvedSetting{{Key: schoolsettings.KeyReviewMode, Value: s.mode, Source: "school"}}
	}
	return out, nil
}

// --- the flow under test ---

type rig struct {
	flow     *Flow
	learning *fakeLearning
	model    *fakeModel
	log      recLog
	settings fakeSettings
}

type rigOption func(*rig)

func withSettings(s fakeSettings) rigOption { return func(r *rig) { r.settings = s } }

// newTestEngine builds the engine of the default policy with the three specs
// (bootstrap's list cannot be imported here: it imports this package).
func newTestEngine(t *testing.T) *flow.Engine {
	t.Helper()
	eng, err := flow.New(policy.Default(), []flow.Spec{material.Spec(), review.Spec(), Spec()})
	if err != nil {
		t.Fatalf("flow.New: %v", err)
	}
	return eng
}

func newRig(t *testing.T, learning *fakeLearning, model *fakeModel, opts ...rigOption) *rig {
	t.Helper()
	r := &rig{learning: learning, model: model, log: newRecLog(),
		settings: fakeSettings{mode: schoolsettings.ReviewModeLocal}}
	for _, o := range opts {
		o(r)
	}
	f, err := New(Config{
		Engine: newTestEngine(t), Settings: r.settings, Learning: learning, Reporter: learning,
		Executors: map[string]Executor{
			schoolsettings.ReviewModeLocal: {Provider: model, Cause: ollama.NewTranslator(nil, nil)},
		},
		Logger: r.log,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.flow = f
	return r
}

func pendingSource(questionType string) m2m.PrepSourceResponse {
	return m2m.PrepSourceResponse{
		QuestionID: "q-1", AssessmentID: "assessment-1", SchoolID: "school-1",
		QuestionType: questionType, QuestionText: "¿Explica la fotosíntesis?",
		SourceHash: "hash-1", LLMPrepStatus: "pending",
	}
}

func prepEvent(t *testing.T, questionID string) []byte {
	t.Helper()
	evt := events.QuestionPrepRequestedEvent{EventType: EventType}
	evt.Payload.QuestionID = questionID
	evt.Payload.AssessmentID = "assessment-1"
	evt.Payload.Reason = "created"
	b, err := json.Marshal(evt)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// process runs the flow over q-1 and requires the message to be acked (nil): nothing
// but a malformed event may reach the dead-letter queue.
func process(t *testing.T, r *rig) {
	t.Helper()
	if err := r.flow.Process(context.Background(), prepEvent(t, "q-1")); err != nil {
		t.Fatalf("Process debe confirmar el mensaje (nil), salió %v", err)
	}
}
