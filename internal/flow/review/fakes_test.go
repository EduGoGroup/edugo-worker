package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/flow/prep"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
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
	return l.filter(func(e logEntry) bool { return e.msg == msg })
}
func (l recLog) filter(keep func(logEntry) bool) []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logEntry
	for _, e := range *l.entries {
		if keep(e) {
			out = append(out, e)
		}
	}
	return out
}

// --- clock ---

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Now()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// --- model ---

// modelCall is one call the model received: its op and the temperature it asked for.
type modelCall struct {
	op   string
	temp *float64
}

// fakeModel answers from a script per op (the last reply repeats; an op without a script
// answers a valid verdict) and counts calls and temperatures. onCall runs before replying.
type fakeModel struct {
	mu     sync.Mutex
	script map[string][]scriptedReply
	byText map[string][]scriptedReply // review_answer by student answer, before script
	used   map[string]int
	calls  []modelCall
	onCall func(op string)
	// turn, if set, is taken on every call like ollama.Provider does; turnErr keeps the
	// first wait that failed (a held turn passes at once).
	turn    *inferencecap.Limiter
	turnErr error
}

func (m *fakeModel) take(ctx context.Context) {
	if m.turn == nil {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	release, err := m.turn.Acquire(waitCtx)
	if err != nil {
		m.mu.Lock()
		if m.turnErr == nil {
			m.turnErr = err
		}
		m.mu.Unlock()
		return
	}
	release()
}

func newFakeModel(script map[string][]scriptedReply) *fakeModel {
	if script == nil {
		script = map[string][]scriptedReply{}
	}
	return &fakeModel{script: script, byText: map[string][]scriptedReply{}, used: map[string]int{}}
}

func (m *fakeModel) next(op, key string, temp *float64) scriptedReply {
	m.mu.Lock()
	m.calls = append(m.calls, modelCall{op: op, temp: temp})
	replies, k := m.script[op], op
	if r, ok := m.byText[key]; ok && key != "" {
		replies, k = r, "text:"+key
	}
	i := m.used[k]
	m.used[k]++
	hook := m.onCall
	m.mu.Unlock()
	if hook != nil {
		hook(op)
	}
	if len(replies) == 0 {
		switch op {
		case "check_criterion":
			return validCriterion
		case "extract_ideas":
			return scriptedReply{ideas: []string{"una idea"}}
		case "judge_pair":
			return validPair
		}
		return validOpen
	}
	if i >= len(replies) {
		i = len(replies) - 1
	}
	return replies[i]
}

func (m *fakeModel) ops() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.calls))
	for i, c := range m.calls {
		out[i] = c.op
	}
	return out
}

func (m *fakeModel) temps() []*float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*float64, len(m.calls))
	for i, c := range m.calls {
		out[i] = c.temp
	}
	return out
}

func (m *fakeModel) ReviewAnswer(ctx context.Context, req llm.ReviewRequest) (llm.ReviewResult, error) {
	m.take(ctx)
	return m.next("review_answer", req.StudentAnswer, req.Temperature).result()
}

func (m *fakeModel) JudgePairEquivalence(ctx context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	m.take(ctx)
	return m.next("judge_pair", "", req.Temperature).result()
}

func (m *fakeModel) CheckCriterion(ctx context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	m.take(ctx)
	return m.next("check_criterion", "", req.Temperature).result()
}

func (m *fakeModel) ExtractIdeas(ctx context.Context, _ llm.ExtractIdeasRequest) ([]string, error) {
	m.take(ctx)
	r := m.next("extract_ideas", "", nil)
	return r.ideas, r.err
}

func (m *fakeModel) GenerateAssessment(context.Context, llm.MaterialInput, llm.GenerationParams) (json.RawMessage, error) {
	return nil, errors.New("not used")
}
func (m *fakeModel) PrepareQuestion(context.Context, llm.PrepRequest) (json.RawMessage, error) {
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

// Errors the model double can return.
var (
	errRefused   = fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
	errUntracked = errors.New("algo que nadie tradujo")
	errQualityX  = fmt.Errorf("%w: ideas no parseables", llm.ErrLLMQuality)
)

// --- learning ---

// fakeLearning is learning in memory for one attempt: pending answers lose their
// pending state once written; marks travel back in GetPendingAnswers.
type fakeLearning struct {
	mu          sync.Mutex
	answers     []m2m.PendingAnswer
	reviewed    map[string]m2m.AnswerReviewRequest
	marks       map[string]string
	writeErr    map[string]error
	markErr     error
	claimErr    error
	pendingErr  error
	finalizeErr error
	events      []string
	claims      int
	releases    int
	finalizes   int
	writes      int
	markWrites  int
	// releaseCtx is what ReleaseClaim saw last: its context's error and time left.
	releaseCtxErr error
	releaseLeft   time.Duration
}

func newFakeLearning(answers ...m2m.PendingAnswer) *fakeLearning {
	return &fakeLearning{answers: answers, reviewed: map[string]m2m.AnswerReviewRequest{},
		marks: map[string]string{}, writeErr: map[string]error{}}
}

func (l *fakeLearning) event(e string) {
	l.events = append(l.events, e)
}

func (l *fakeLearning) Claim(context.Context, string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.claims++
	l.event("claim")
	return l.claimErr
}

func (l *fakeLearning) ReleaseClaim(ctx context.Context, _ string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseCtxErr = ctx.Err()
	if d, ok := ctx.Deadline(); ok {
		l.releaseLeft = time.Until(d)
	}
	l.releases++
	l.event("release")
	return nil
}

func (l *fakeLearning) GetPendingAnswers(_ context.Context, attemptID string) (m2m.PendingAnswersResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.event("list")
	if l.pendingErr != nil {
		return m2m.PendingAnswersResponse{}, l.pendingErr
	}
	out := m2m.PendingAnswersResponse{AttemptID: attemptID}
	for _, a := range l.answers {
		if _, done := l.reviewed[a.AnswerID]; done {
			continue
		}
		a.AIReviewReason = l.marks[a.AnswerID]
		out.Answers = append(out.Answers, a)
	}
	return out, nil
}

func (l *fakeLearning) PostAnswerReview(_ context.Context, _, answerID string, review m2m.AnswerReviewRequest) (m2m.AnswerReviewResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.event("write:" + answerID)
	if err := l.writeErr[answerID]; err != nil {
		return m2m.AnswerReviewResponse{}, err
	}
	l.writes++
	l.reviewed[answerID] = review
	return m2m.AnswerReviewResponse{AnswerID: answerID, ReviewStatus: "ai_reviewed"}, nil
}

func (l *fakeLearning) MarkAnswerReason(_ context.Context, _, answerID, reason string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.event("mark:" + answerID)
	if l.markErr != nil {
		return l.markErr
	}
	l.markWrites++
	l.marks[answerID] = reason
	return nil
}

func (l *fakeLearning) FinalizeAttempt(_ context.Context, attemptID string) (m2m.FinalizeResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.event("finalize")
	if l.finalizeErr != nil {
		return m2m.FinalizeResponse{}, l.finalizeErr
	}
	l.finalizes++
	return m2m.FinalizeResponse{AttemptID: attemptID, Status: "completed"}, nil
}

// --- settings and reporter ---

type fakeSettings struct {
	settings m2m.SchoolSettings
	err      error
}

func (s fakeSettings) GetSettings(context.Context, string) (m2m.SchoolSettings, error) {
	return s.settings, s.err
}

func settingsWith(pairs ...string) m2m.SchoolSettings {
	s := m2m.SchoolSettings{SchoolID: "school-1"}
	for i := 0; i+1 < len(pairs); i += 2 {
		s.Settings = append(s.Settings, m2m.ResolvedSetting{Key: pairs[i], Value: pairs[i+1], Source: "school"})
	}
	return s
}

type fakeReporter struct {
	mu   sync.Mutex
	reqs []m2m.FailureReportRequest
}

func (r *fakeReporter) Report(_ context.Context, req m2m.FailureReportRequest) (m2m.FailureReportResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
	return m2m.FailureReportResponse{Status: "recorded"}, nil
}

func (r *fakeReporter) all() []m2m.FailureReportRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]m2m.FailureReportRequest(nil), r.reqs...)
}

// --- the flow under test ---

type rig struct {
	flow     *Flow
	eng      *flow.Engine
	learning *fakeLearning
	model    *fakeModel
	reporter *fakeReporter
	log      recLog
	clock    *fakeClock
	settings fakeSettings
	executor Executor
}

// rigOption tunes the rig before the flow is built.
type rigOption func(*rig)

func withSettings(s fakeSettings) rigOption     { return func(r *rig) { r.settings = s } }
func withExecutor(fn func(*Executor)) rigOption { return func(r *rig) { fn(&r.executor) } }
func withReviewFlow(reviewFlow string) rigOption {
	return func(r *rig) {
		r.settings = fakeSettings{settings: settingsWith(schoolsettings.KeyReviewMode, schoolsettings.ReviewModeLocal,
			schoolsettings.KeyReviewFlow, reviewFlow)}
	}
}

// newTestEngine builds the engine of the default policy with the material and review
// specs (bootstrap's list cannot be imported here: it imports this package).
func newTestEngine(t *testing.T, clock *fakeClock) *flow.Engine {
	t.Helper()
	eng, err := flow.New(policy.Default(), []flow.Spec{material.Spec(), Spec(), prep.Spec()}, flow.WithClock(clock.Now))
	if err != nil {
		t.Fatalf("flow.New: %v", err)
	}
	return eng
}

func newRig(t *testing.T, learning *fakeLearning, model *fakeModel, opts ...rigOption) *rig {
	t.Helper()
	r := &rig{learning: learning, model: model, reporter: &fakeReporter{}, log: newRecLog(), clock: newFakeClock()}
	r.settings = fakeSettings{settings: settingsWith(schoolsettings.KeyReviewMode, schoolsettings.ReviewModeLocal,
		schoolsettings.KeyReviewFlow, schoolsettings.ReviewFlowDirect)}
	r.executor = Executor{Mode: schoolsettings.ReviewModeLocal, Provider: model, Cause: ollama.NewTranslator(nil, nil)}
	for _, o := range opts {
		o(r)
	}
	r.eng = newTestEngine(t, r.clock)
	lock, _ := policy.Default().Lock(string(Kind))
	f, err := New(Config{
		Engine: r.eng, Settings: r.settings, Learning: learning, Reporter: r.reporter,
		Executors: map[string]Executor{schoolsettings.ReviewModeLocal: r.executor},
		Lock:      lock, Clock: r.clock.Now, Logger: r.log,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r.flow = f
	return r
}

func reviewEvent(t *testing.T, attemptID string, types ...string) []byte {
	t.Helper()
	if len(types) == 0 {
		types = []string{llm.QuestionTypeOpenEnded}
	}
	evt := events.AttemptReviewRequestedEvent{EventType: EventType}
	evt.Payload.AttemptID = attemptID
	evt.Payload.AssessmentID = "assessment-1"
	evt.Payload.SchoolID = "school-1"
	for i, qt := range types {
		evt.Payload.Answers = append(evt.Payload.Answers, events.AttemptReviewAnswerRef{
			AnswerID: fmt.Sprintf("ref-%d", i+1), QuestionType: qt})
	}
	b, err := json.Marshal(evt)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func openAnswer(id string) m2m.PendingAnswer {
	return m2m.PendingAnswer{
		AnswerID: id, QuestionID: "q-" + id, QuestionType: llm.QuestionTypeOpenEnded,
		QuestionText: "¿Explica la fotosíntesis?", ExpectedAnswer: "conversión de luz en energía química",
		StudentAnswer: "respuesta " + id, Points: 10,
	}
}

func process(t *testing.T, r *rig, payload []byte) {
	t.Helper()
	if err := r.flow.Process(context.Background(), payload); err != nil {
		t.Fatalf("Process debe confirmar el mensaje (nil), salió %v", err)
	}
}

func tempsText(ts []*float64) []string {
	out := make([]string, len(ts))
	for i, v := range ts {
		if v == nil {
			out[i] = "nil"
		} else {
			out[i] = fmt.Sprintf("%.1f", *v)
		}
	}
	return out
}

// watchedLimiter is a cap of 1 that reports every change of its wait queue.
func watchedLimiter() (*inferencecap.Limiter, <-chan int) {
	limiter := inferencecap.New("local", 1, nil)
	changes := make(chan int, 1024)
	limiter.OnQueueChange(func(waiting int) { changes <- waiting })
	return limiter, changes
}

func waitTurnQueue(t *testing.T, changes <-chan int, n int) {
	t.Helper()
	guard := time.After(5 * time.Second)
	for {
		select {
		case got := <-changes:
			if got == n {
				return
			}
		case <-guard:
			t.Fatalf("la fila del turno no llegó a %d", n)
		}
	}
}
