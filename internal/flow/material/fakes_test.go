package material

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/prep"
	"github.com/EduGoGroup/edugo-worker/internal/flow/review"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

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
	t  testing.TB // when set, any job write with phase > 1 fails the test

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
	chunkReasons  map[string]string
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
	deliverAttempts     int
	deliverAssessmentID string
	deliverQuestions    int
	deliverErr          error
}

func (s *fakeStore) checkJobID(jobID string) error {
	if s.job != nil && s.job.JobID != "" && jobID != s.job.JobID {
		return fmt.Errorf("unexpected jobID %q, want %q", jobID, s.job.JobID)
	}
	return nil
}

// guardPhase rejects job writes with phase > 1: the worker never writes phase 2 (only
// DeliverJob moves a job there), and learning's GREATEST would make it stick.
func (s *fakeStore) guardPhase(op string, phase int16) {
	if s.t != nil && phase > 1 {
		s.t.Errorf("%s con phase=%d: el worker nunca escribe phase > 1", op, phase)
	}
}

func (s *fakeStore) snapshotJobLocked() *m2m.PipelineJob {
	if s.job == nil {
		return nil
	}
	cp := *s.job
	if len(s.pendingChunks) > 0 {
		counts := make(map[string]int, 3)
		degraded := 0
		for _, c := range s.pendingChunks {
			st := c.Status
			if st == "" {
				st = "pending"
			}
			counts[st]++
			if st == "done" && s.chunkReasons[c.ChunkID] != "" {
				degraded++
			}
		}
		cp.ChunkCounts = counts
		cp.ChunksDegraded = degraded
	} else if s.job.ChunkCounts != nil {
		counts := make(map[string]int, len(s.job.ChunkCounts))
		for k, v := range s.job.ChunkCounts {
			counts[k] = v
		}
		cp.ChunkCounts = counts
	}
	return &cp
}

func (s *fakeStore) retryFailedJob() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job == nil {
		return
	}
	s.job.Status = "pending"
	s.job.ReasonCode = nil
	s.job.LastError = nil
	s.job.WaitingOn = nil
}

func (s *fakeStore) GetJob(ctx context.Context, jobID string) (*m2m.PipelineJob, error) {
	s.mu.Lock()
	if err := s.checkJobID(jobID); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.getJobCalls++
	call, snap, fn, err := s.getJobCalls, s.snapshotJobLocked(), s.onGetJob, s.getJobErr
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, snap)
	}
	if err != nil || snap == nil {
		return nil, err
	}
	return snap, nil
}

func (s *fakeStore) UpdateJobStatus(ctx context.Context, jobID string, status string, phase int16, lastError *string) error {
	s.guardPhase("UpdateJobStatus", phase)
	s.mu.Lock()
	if err := s.checkJobID(jobID); err != nil {
		s.mu.Unlock()
		return err
	}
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

func (s *fakeStore) ParkJob(ctx context.Context, jobID string, phase int16, reasonCode string) error {
	s.guardPhase("ParkJob", phase)
	s.mu.Lock()
	if err := s.checkJobID(jobID); err != nil {
		s.mu.Unlock()
		return err
	}
	s.parkCalls = append(s.parkCalls, parkCall{phase: phase, reasonCode: reasonCode, ctxErr: ctx.Err()})
	if s.job != nil && s.parkErr == nil {
		s.job.Status = "processing"
		if phase > s.job.Phase {
			s.job.Phase = phase
		}
		w, rc := m2m.WaitingOnService, reasonCode
		s.job.WaitingOn, s.job.ReasonCode = &w, &rc
	}
	fn, err := s.onPark, s.parkErr
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, phase, reasonCode)
	}
	return err
}

func (s *fakeStore) FailJob(_ context.Context, jobID string, phase int16, lastError string, reasonCode *string) error {
	s.guardPhase("FailJob", phase)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkJobID(jobID); err != nil {
		return err
	}
	var rc *string
	if reasonCode != nil {
		v := *reasonCode
		rc = &v
	}
	s.failCalls = append(s.failCalls, failCall{phase: phase, lastError: lastError, reasonCode: rc})
	if s.failErr == nil && s.job != nil {
		if phase > s.job.Phase {
			s.job.Phase = phase
		}
		s.job.Status = "failed"
		s.job.ReasonCode = rc
		le := lastError
		s.job.LastError = &le
	}
	return s.failErr
}

func (s *fakeStore) GetFileURL(_ context.Context, jobID string) (*m2m.PresignedFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkJobID(jobID); err != nil {
		return nil, err
	}
	s.getFileURLCalls++
	return s.fileURL, s.fileURLErr
}

func (s *fakeStore) SaveChunks(_ context.Context, jobID string, chunks []m2m.ChunkInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkJobID(jobID); err != nil {
		return err
	}
	s.saveChunksCalls++
	if s.saveChunksErr != nil {
		return s.saveChunksErr
	}
	s.savedChunks = append([]m2m.ChunkInput(nil), chunks...)
	if len(s.pendingChunks) == 0 {
		for _, c := range chunks {
			s.pendingChunks = append(s.pendingChunks, &m2m.NextChunk{
				ChunkID: fmt.Sprintf("chunk-%d", c.Seq+1), JobID: jobID, Seq: c.Seq, ChunkText: c.ChunkText, Status: "pending",
			})
		}
	}
	return nil
}

func (s *fakeStore) GetNextPendingChunk(_ context.Context, jobID string) (*m2m.NextChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkJobID(jobID); err != nil {
		return nil, err
	}
	s.getNextCalls++
	if s.getNextErr != nil {
		return nil, s.getNextErr
	}
	for _, ch := range s.pendingChunks {
		if ch.Status == "" || ch.Status == "pending" {
			cp := *ch
			return &cp, nil
		}
	}
	return nil, nil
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
	for _, ch := range s.pendingChunks {
		if ch.ChunkID == chunkID {
			ch.Status = "done"
			break
		}
	}
	if reasonCode != nil && *reasonCode != "" {
		if s.chunkReasons == nil {
			s.chunkReasons = make(map[string]string)
		}
		s.chunkReasons[chunkID] = *reasonCode
	}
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
	for _, ch := range s.pendingChunks {
		if ch.ChunkID == chunkID {
			ch.Status = "failed"
			break
		}
	}
	s.failedChunks = append(s.failedChunks, failedChunkCall{chunkID: chunkID, reason: reason, reasonCode: reasonCode})
	return nil
}

func (s *fakeStore) ListCandidates(_ context.Context, jobID string) ([]m2m.CandidateRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkJobID(jobID); err != nil {
		return nil, err
	}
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

func (s *fakeStore) GetJobIdeas(_ context.Context, jobID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkJobID(jobID); err != nil {
		return nil, err
	}
	return append([]string(nil), s.jobIdeas...), s.getJobIdeasErr
}

func (s *fakeStore) ChunkText(_ context.Context, chunkID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chunkTexts[chunkID], nil
}

func (s *fakeStore) DeliverJob(_ context.Context, jobID string, outcome, reasonCode *string) (string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkJobID(jobID); err != nil {
		return "", 0, err
	}
	s.deliverAttempts++
	if s.deliverErr != nil {
		return "", 0, s.deliverErr
	}
	if s.job != nil && (s.job.Status != "processing" || s.job.Phase != 1 || s.job.AssessmentID != nil) {
		return "", 0, m2m.ErrPipelineConflict
	}
	s.deliverCalls = append(s.deliverCalls, deliverCall{outcome: outcome, reasonCode: reasonCode})
	id, q := s.deliverAssessmentID, s.deliverQuestions
	if id == "" {
		id = "assess-1"
	}
	if q == 0 {
		q = 5
	}
	if s.job != nil {
		s.job.Status, s.job.Phase, s.job.AssessmentID = "done", 2, &id
		s.job.Outcome, s.job.ReasonCode = outcome, reasonCode
	}
	return id, q, nil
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
			t:       t,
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
	eng, err := flow.New(policy.Default(), []flow.Spec{Spec(), review.Spec(), prep.Spec()}, flow.WithObserver(func(ev flow.TryEvent) {
		if ev.Cause == flow.CauseUnknown {
			log.Warn(flow.LogUnknownUncaught, "flow", string(ev.Flow), "step", string(ev.Step), "try", ev.Try, "error", ev.Err)
		}
	}))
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
			Engine: eng, Flow: Kind, LocalCause: cfg.GenerateCause, APICause: nil,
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
