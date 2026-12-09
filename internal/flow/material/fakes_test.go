package material

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

type logEntry struct {
	level  string
	msg    string
	fields []any
}

type testLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

func (l *testLogger) record(level, msg string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, logEntry{level: level, msg: msg, fields: fields})
}
func (l *testLogger) Debug(msg string, kvs ...any) { l.record("debug", msg, kvs...) }
func (l *testLogger) Info(msg string, kvs ...any)  { l.record("info", msg, kvs...) }
func (l *testLogger) Warn(msg string, kvs ...any)  { l.record("warn", msg, kvs...) }
func (l *testLogger) Error(msg string, kvs ...any) { l.record("error", msg, kvs...) }
func (l *testLogger) Fatal(msg string, kvs ...any) { l.record("fatal", msg, kvs...) }
func (l *testLogger) Sync() error                  { return nil }
func (l *testLogger) With(...any) logger.Logger    { return l }
func (l *testLogger) countMsg(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.entries {
		if e.msg == msg {
			n++
		}
	}
	return n
}

type fakeSettings struct {
	mu       sync.Mutex
	calls    int
	settings m2m.SchoolSettings
	err      error
}

func (s *fakeSettings) GetSettings(context.Context, string) (m2m.SchoolSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.settings, s.err
}
func (s *fakeSettings) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type fakeExtractor struct {
	mu     sync.Mutex
	calls  int
	result *pdf.ExtractionResult
	err    error
}

func (e *fakeExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	res, err := e.ExtractWithMetadata(ctx, r)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}
func (e *fakeExtractor) ExtractWithMetadata(_ context.Context, r io.Reader) (*pdf.ExtractionResult, error) {
	_, _ = io.Copy(io.Discard, r)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	return e.result, e.err
}

type fakeDownloader struct {
	mu    sync.Mutex
	calls int
	data  []byte
	err   error
}

func (d *fakeDownloader) fnCall(context.Context, string, int64) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return d.data, d.err
}
func (d *fakeDownloader) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

type (
	updateCall struct {
		status    string
		phase     int16
		lastError *string
	}
	parkCall struct {
		phase      int16
		reasonCode string
		ctxErr     error
	}
	failCall struct {
		phase      int16
		lastError  string
		reasonCode *string
	}
	savedArtifactCall struct {
		chunkID    string
		summary    *string
		artifacts  json.RawMessage
		reasonCode *string
		candidates []m2m.CandidatePayload
	}
	failedChunkCall struct {
		chunkID, reason string
		reasonCode      *string
	}
	deliverCall struct{ outcome, reasonCode *string }
)

type fakeStore struct {
	mu sync.Mutex

	job         *m2m.PipelineJob
	getJobCalls int
	getJobErr   error
	onGetJob    func(ctx context.Context, call int, cur *m2m.PipelineJob) (*m2m.PipelineJob, error)

	updateCalls []updateCall
	updateErr   error
	onUpdate    func(ctx context.Context, call int, status string, phase int16) error

	parkCalls []parkCall
	parkErr   error
	onPark    func(ctx context.Context, phase int16, reasonCode string) error

	failCalls []failCall
	failErr   error

	fileURL         *m2m.PresignedFile
	fileURLErr      error
	getFileURLCalls int

	savedChunks     []m2m.ChunkInput
	saveChunksCalls int
	saveChunksErr   error

	pendingChunks []*m2m.NextChunk
	pendingIdx    int
	getNextCalls  int
	getNextErr    error

	savedArtifacts     []savedArtifactCall
	saveArtifactsErr   error
	failedChunks       []failedChunkCall
	markChunkFailedErr error

	candidates            []m2m.CandidateRecord
	listCandidatesCalls   int
	listCandidatesErr     error
	updateCandidatesBatch [][]m2m.CandidateUpdate
	updateCandidatesErr   error

	jobIdeas       []string
	getJobIdeasErr error
	chunkTexts     map[string]string

	deliverCalls        []deliverCall
	deliverAssessmentID string
	deliverQuestions    int
	deliverErr          error
}

func (s *fakeStore) GetJob(ctx context.Context, _ string) (*m2m.PipelineJob, error) {
	s.mu.Lock()
	s.getJobCalls++
	call, cur, fn, err := s.getJobCalls, s.job, s.onGetJob, s.getJobErr
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, cur)
	}
	if err != nil || cur == nil {
		return nil, err
	}
	cp := *cur
	return &cp, nil
}

func (s *fakeStore) UpdateJobStatus(ctx context.Context, _ string, status string, phase int16, lastError *string) error {
	s.mu.Lock()
	s.updateCalls = append(s.updateCalls, updateCall{status: status, phase: phase, lastError: lastError})
	if s.job != nil && status == "processing" && s.updateErr == nil {
		s.job.Status = status
		if phase > s.job.Phase {
			s.job.Phase = phase
		}
		s.job.WaitingOn = nil
	}
	call, fn, err := len(s.updateCalls), s.onUpdate, s.updateErr
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, status, phase)
	}
	return err
}

func (s *fakeStore) ParkJob(ctx context.Context, _ string, phase int16, reasonCode string) error {
	s.mu.Lock()
	s.parkCalls = append(s.parkCalls, parkCall{phase: phase, reasonCode: reasonCode, ctxErr: ctx.Err()})
	if s.job != nil && s.parkErr == nil && phase > s.job.Phase {
		s.job.Phase = phase
	}
	fn, err := s.onPark, s.parkErr
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, phase, reasonCode)
	}
	return err
}

func (s *fakeStore) FailJob(_ context.Context, _ string, phase int16, lastError string, reasonCode *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rc *string
	if reasonCode != nil {
		v := *reasonCode
		rc = &v
	}
	s.failCalls = append(s.failCalls, failCall{phase: phase, lastError: lastError, reasonCode: rc})
	return s.failErr
}

func (s *fakeStore) GetFileURL(context.Context, string) (*m2m.PresignedFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getFileURLCalls++
	return s.fileURL, s.fileURLErr
}

func (s *fakeStore) SaveChunks(_ context.Context, _ string, chunks []m2m.ChunkInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveChunksCalls++
	if s.saveChunksErr != nil {
		return s.saveChunksErr
	}
	s.savedChunks = append([]m2m.ChunkInput(nil), chunks...)
	if len(s.pendingChunks) == 0 {
		for _, c := range chunks {
			s.pendingChunks = append(s.pendingChunks, &m2m.NextChunk{
				ChunkID: fmt.Sprintf("chunk-%d", c.Seq+1), JobID: "job-1", Seq: c.Seq, ChunkText: c.ChunkText, Status: "pending",
			})
		}
	}
	return nil
}

func (s *fakeStore) GetNextPendingChunk(context.Context, string) (*m2m.NextChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getNextCalls++
	if s.getNextErr != nil || s.pendingIdx >= len(s.pendingChunks) {
		return nil, s.getNextErr
	}
	next := s.pendingChunks[s.pendingIdx]
	s.pendingIdx++
	return next, nil
}

func (s *fakeStore) SaveChunkArtifacts(_ context.Context, chunkID string, summary *string, artifacts json.RawMessage, reasonCode *string, candidates []m2m.CandidatePayload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveArtifactsErr != nil {
		return s.saveArtifactsErr
	}
	s.savedArtifacts = append(s.savedArtifacts, savedArtifactCall{
		chunkID: chunkID, summary: summary, artifacts: artifacts, reasonCode: reasonCode,
		candidates: append([]m2m.CandidatePayload(nil), candidates...),
	})
	seq := len(s.savedArtifacts) - 1
	for i, c := range candidates {
		st := c.Status
		if st == "" {
			st = "candidate"
		}
		s.candidates = append(s.candidates, m2m.CandidateRecord{
			ID: fmt.Sprintf("%s-cand-%d", chunkID, i), ChunkID: chunkID, ChunkSequence: seq, Payload: c.Payload, Status: st,
		})
	}
	return nil
}

func (s *fakeStore) MarkChunkFailed(_ context.Context, chunkID, reason string, reasonCode *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.markChunkFailedErr != nil {
		return s.markChunkFailedErr
	}
	s.failedChunks = append(s.failedChunks, failedChunkCall{chunkID: chunkID, reason: reason, reasonCode: reasonCode})
	return nil
}

func (s *fakeStore) ListCandidates(context.Context, string) ([]m2m.CandidateRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCandidatesCalls++
	if s.listCandidatesErr != nil {
		return nil, s.listCandidatesErr
	}
	out := make([]m2m.CandidateRecord, len(s.candidates))
	copy(out, s.candidates)
	return out, nil
}

func (s *fakeStore) UpdateCandidates(_ context.Context, updates []m2m.CandidateUpdate) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updateCandidatesErr != nil {
		return 0, s.updateCandidatesErr
	}
	s.updateCandidatesBatch = append(s.updateCandidatesBatch, updates)
	for _, u := range updates {
		for i := range s.candidates {
			if s.candidates[i].ID != u.ID {
				continue
			}
			if u.Status != nil {
				s.candidates[i].Status = *u.Status
			}
			if u.DedupeGroup != nil {
				s.candidates[i].DedupeGroup = u.DedupeGroup
			}
			if u.Score != nil {
				v := *u.Score
				s.candidates[i].Score = &v
			}
			if len(u.Embedding) > 0 {
				s.candidates[i].Embedding = u.Embedding
			}
		}
	}
	return len(updates), nil
}

func (s *fakeStore) GetJobIdeas(context.Context, string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.jobIdeas...), s.getJobIdeasErr
}

func (s *fakeStore) ChunkText(_ context.Context, chunkID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chunkTexts[chunkID], nil
}

func (s *fakeStore) DeliverJob(_ context.Context, _ string, outcome, reasonCode *string) (string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deliverCalls = append(s.deliverCalls, deliverCall{outcome: outcome, reasonCode: reasonCode})
	if s.deliverErr != nil {
		return "", 0, s.deliverErr
	}
	if s.job != nil && (s.job.Status != "processing" || s.job.Phase != 1) {
		return "", 0, m2m.ErrPipelineConflict
	}
	id, q := s.deliverAssessmentID, s.deliverQuestions
	if id == "" {
		id = "assess-1"
	}
	if q == 0 {
		q = 5
	}
	return id, q, nil
}

type fakeProvider struct {
	mu           sync.Mutex
	digestCalls  []llm.DigestChunkInput
	digestFn     func(ctx context.Context, call int, in llm.DigestChunkInput) (*llm.DigestChunkResult, error)
	proposeCalls []llm.ProposeQuestionsInput
	proposeFn    func(ctx context.Context, call int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error)
	verifyCalls  []llm.VerifyCandidateRequest
	verifyFn     func(ctx context.Context, call int, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error)
}

func (p *fakeProvider) DigestChunk(ctx context.Context, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
	p.mu.Lock()
	p.digestCalls = append(p.digestCalls, in)
	call, fn := len(p.digestCalls), p.digestFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, in)
	}
	return defaultDigest(in.ChunkText), nil
}

func (p *fakeProvider) ProposeQuestions(ctx context.Context, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
	p.mu.Lock()
	p.proposeCalls = append(p.proposeCalls, in)
	call, fn := len(p.proposeCalls), p.proposeFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, in)
	}
	return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
}

func (p *fakeProvider) VerifyCandidate(ctx context.Context, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
	p.mu.Lock()
	p.verifyCalls = append(p.verifyCalls, req)
	call, fn := len(p.verifyCalls), p.verifyFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, req)
	}
	return llm.VerifySupported, nil
}

func (p *fakeProvider) proposeCallsForType(qt string) []llm.ProposeQuestionsInput {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []llm.ProposeQuestionsInput
	for _, c := range p.proposeCalls {
		if c.QuestionType == qt {
			out = append(out, c)
		}
	}
	return out
}

type fakeEmbedder struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, texts []string) ([][]float32, error)
}

func (e *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.calls++
	fn := e.fn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, texts)
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, 4)
		v[i%4] = 1
		if i >= 4 {
			v[(i+1)%4] = 0.25 * float32(i)
		}
		out[i] = v
	}
	return out, nil
}

type fakePairJudge struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, call int, req llm.PairEquivalenceRequest) (llm.ReviewResult, error)
}

func (j *fakePairJudge) JudgePairEquivalence(ctx context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	j.mu.Lock()
	j.calls++
	call, fn := j.calls, j.fn
	j.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, req)
	}
	return llm.ReviewResult{Verdict: llm.VerdictIncorrect, Score: 0}, nil
}

type fakeRelevanceJudge struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, call int, req llm.RelevanceRequest) (llm.RelevanceResult, error)
}

func (j *fakeRelevanceJudge) ScoreRelevance(ctx context.Context, req llm.RelevanceRequest) (llm.RelevanceResult, error) {
	j.mu.Lock()
	j.calls++
	call, fn := j.calls, j.fn
	j.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, req)
	}
	return llm.RelevanceResult{Score: 0.9, Rationale: "central"}, nil
}

type testHarness struct {
	flow     *Flow
	engine   *flow.Engine
	store    *fakeStore
	settings *fakeSettings
	extract  *fakeExtractor
	dl       *fakeDownloader
	provider *fakeProvider
	embedder *fakeEmbedder
	pair     *fakePairJudge
	rel      *fakeRelevanceJudge
	log      *testLogger
	probeErr error
}

func newTestHarness(t *testing.T, opts ...func(*testHarness, *Config)) *testHarness {
	t.Helper()
	log := &testLogger{}
	h := &testHarness{
		log: log,
		store: &fakeStore{
			job:     &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "pending", Phase: 0},
			fileURL: &m2m.PresignedFile{URL: "https://storage.example/doc.pdf"},
		},
		settings: &fakeSettings{settings: m2m.SchoolSettings{
			SchoolID: "school-1",
			Settings: []m2m.ResolvedSetting{{Key: schoolsettings.KeyPipelineMode, Value: schoolsettings.PipelineModeOn}},
		}},
		extract:  &fakeExtractor{result: &pdf.ExtractionResult{Text: "Contenido educativo del material para generar preguntas."}},
		dl:       &fakeDownloader{data: []byte("%PDF-1.4 mock")},
		provider: &fakeProvider{},
		embedder: &fakeEmbedder{},
		pair:     &fakePairJudge{},
		rel:      &fakeRelevanceJudge{},
	}
	eng, err := flow.New(policy.Default(), []flow.Spec{Spec()}, flow.WithObserver(NewObserver(log)))
	if err != nil {
		t.Fatalf("flow.New: %v", err)
	}
	h.engine = eng
	ollamaCause := ollama.NewTranslator(func(context.Context) error { return h.probeErr }, nil)
	m2mCause := m2m.NewTranslator()
	cfg := Config{
		Engine: eng, Settings: h.settings, Store: h.store, Extractor: h.extract,
		Download: h.dl.fnCall, Provider: h.provider, ChunkConfig: chunking.DefaultConfig(),
		DownloadMaxBytes: 10 * 1024 * 1024, HeartbeatInterval: 50 * time.Millisecond, ParkTimeout: time.Second,
		SettingsCause: m2mCause, LearningCause: m2mCause, DownloadCause: m2m.NewDownloadTranslator(),
		PDFCause: pdf.NewTranslator(), GenerateCause: ollamaCause, Running: NewRunning(), Logger: log,
	}
	for _, opt := range opts {
		opt(h, &cfg)
	}
	cfg.Reduce = ReducePasses{
		Dedupe: reduce.NewDedupePass(h.store, h.embedder, h.pair, reduce.EngineConfig{
			Engine: eng, Flow: Kind, EmbedCause: cfg.GenerateCause, JudgeCause: cfg.GenerateCause,
		}, reduce.Config{}, log),
		Relevance: reduce.NewRelevancePass(h.store, h.rel, nil, h.store, reduce.RelevanceEngine{
			Engine: eng, Flow: Kind, LocalCause: cfg.GenerateCause, APICause: cfg.GenerateCause,
		}, reduce.RelevanceConfig{}, log),
		Quality:                reduce.NewQualityPass(h.store, log),
		Selection:              reduce.NewSelectionPass(h.store, h.store, log),
		TargetQuestionsDefault: 5,
	}
	h.flow = New(cfg)
	return h
}

func eventPayload(jobID, materialID, schoolID string) []byte {
	raw, _ := json.Marshal(events.MaterialAssessmentRequestedEvent{
		EventType: events.EventTypeMaterialAssessmentRequested,
		Payload:   events.MaterialAssessmentRequestedPayload{JobID: jobID, MaterialID: materialID, SchoolID: schoolID},
	})
	return raw
}
