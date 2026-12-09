package material

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

func setupPendingChunks(h *testHarness, ids ...string) {
	chunks := make([]*m2m.NextChunk, len(ids))
	for i, id := range ids {
		chunks[i] = &m2m.NextChunk{ChunkID: id, JobID: "job-1", Seq: i, ChunkText: "texto " + id, Status: "pending"}
	}
	h.store.job = &m2m.PipelineJob{
		JobID: "job-1", MaterialID: "mat-1", Status: "pending", Phase: 0,
		ChunkCounts: map[string]int{"pending": len(ids)},
	}
	h.store.pendingChunks = chunks
}

func TestFlow_LoopingProposeDegradesChunk(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1", "c2", "c3")

	var c2ProposeTemps []*float64
	verifyC2Calls := 0
	h.provider.digestFn = func(_ context.Context, _ int, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		return defaultDigest(strings.TrimPrefix(in.ChunkText, "texto ")), nil
	}
	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.Artifacts.ChunkTopic == "Tema c2" {
			c2ProposeTemps = append(c2ProposeTemps, in.Temperature)
			return nil, ollama.ErrRepeatLimit
		}
		return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
	}
	h.provider.verifyFn = func(_ context.Context, _ int, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
		if strings.Contains(req.Candidate.QuestionText, "c2") {
			verifyC2Calls++
		}
		return llm.VerifySupported, nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(c2ProposeTemps) != 10 {
		t.Fatalf("propose calls en c2 = %d, quiero 10 (5 tipos × 2 intentos)", len(c2ProposeTemps))
	}
	for i := 1; i < len(c2ProposeTemps); i += 2 {
		if c2ProposeTemps[i] == nil || *c2ProposeTemps[i] != 0.3 {
			t.Fatalf("reintento %d en c2 debía ir a 0.3, got %v", i, c2ProposeTemps[i])
		}
	}
	if verifyC2Calls != 0 {
		t.Fatalf("c2 no debía llamar al verificador, calls=%d", verifyC2Calls)
	}
	if len(h.store.savedArtifacts) != 3 {
		t.Fatalf("debían guardarse 3 chunks, got %d", len(h.store.savedArtifacts))
	}
	c2Saved := h.store.savedArtifacts[1]
	if c2Saved.chunkID != "c2" || c2Saved.reasonCode == nil || *c2Saved.reasonCode != string(ReasonNoCandidatesQuality) {
		t.Fatalf("c2 debía quedar done con reason_code=%q, got %+v", ReasonNoCandidatesQuality, c2Saved)
	}
	if len(h.store.deliverCalls) != 1 {
		t.Fatalf("debía entregar tras procesar c3, deliverCalls=%d", len(h.store.deliverCalls))
	}
	del := h.store.deliverCalls[0]
	if del.outcome == nil || *del.outcome != m2m.JobOutcomeDegraded {
		t.Fatalf("outcome debía ser %q, got %v", m2m.JobOutcomeDegraded, del.outcome)
	}
}

func TestFlow_DigestExhaustedFailsChunk(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1", "c2")

	c1DigestCalls := 0
	h.provider.digestFn = func(_ context.Context, _ int, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		if strings.Contains(in.ChunkText, "c1") {
			c1DigestCalls++
			return nil, ollama.ErrOutputCapped
		}
		return defaultDigest("c2"), nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if c1DigestCalls != 2 {
		t.Fatalf("c1 digest calls = %d, quiero 2", c1DigestCalls)
	}
	if len(h.store.failedChunks) != 1 || h.store.failedChunks[0].chunkID != "c1" {
		t.Fatalf("c1 debía aislarse con MarkChunkFailed: %+v", h.store.failedChunks)
	}
	rc := h.store.failedChunks[0].reasonCode
	if rc == nil || *rc != "digest_exhausted_quality" {
		t.Fatalf("reason_code al aislar c1 = %v, quiero digest_exhausted_quality", rc)
	}
	if got := h.log.countMsg("chunk aislado (fase 1)"); got != 1 {
		t.Fatalf("debía loguear chunk aislado (fase 1) una vez, hubo %d", got)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome == nil || *h.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded {
		t.Fatalf("c2 debía completar y entregar como degraded: %+v", h.store.deliverCalls)
	}
}

func TestFlow_NoValidCandidatesIsDegraded(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1", "c2")

	c1ProposeCalls := 0
	c1VerifyCalls := 0
	h.provider.digestFn = func(_ context.Context, _ int, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		return defaultDigest(strings.TrimPrefix(in.ChunkText, "texto ")), nil
	}
	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.Artifacts.ChunkTopic == "Tema c1" {
			c1ProposeCalls++
			return []materialpipeline.CandidatePayloadV1{}, nil
		}
		return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
	}
	h.provider.verifyFn = func(_ context.Context, _ int, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
		if strings.Contains(req.Candidate.QuestionText, "c1") {
			c1VerifyCalls++
		}
		return llm.VerifySupported, nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if c1ProposeCalls != 5 {
		t.Fatalf("5 listas vacías no se reintentan: propose calls=%d, quiero 5", c1ProposeCalls)
	}
	if c1VerifyCalls != 0 {
		t.Fatalf("0 candidatas -> 0 llamadas al verificador, calls=%d", c1VerifyCalls)
	}
	if len(h.store.savedArtifacts) != 2 {
		t.Fatalf("savedArtifacts = %d, quiero 2", len(h.store.savedArtifacts))
	}
	c1Saved := h.store.savedArtifacts[0]
	if c1Saved.chunkID != "c1" || c1Saved.reasonCode == nil || *c1Saved.reasonCode != string(ReasonNoValidCandidates) {
		t.Fatalf("c1 reason_code = %v, quiero %q", c1Saved.reasonCode, ReasonNoValidCandidates)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome == nil || *h.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded {
		t.Fatalf("job debía entregar degraded: %+v", h.store.deliverCalls)
	}
}

func TestFlow_TimeoutIsolatesChunk(t *testing.T) {
	h := newTestHarness(t)
	h.probeErr = nil
	setupPendingChunks(h, "c1", "c2")

	c1Calls := 0
	h.provider.digestFn = func(_ context.Context, _ int, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		if strings.Contains(in.ChunkText, "c1") {
			c1Calls++
			return nil, context.DeadlineExceeded
		}
		return defaultDigest("c2"), nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if c1Calls != 2 {
		t.Fatalf("2 timeouts en c1 con sonda viva: calls=%d", c1Calls)
	}
	if len(h.store.parkCalls) != 0 {
		t.Fatalf("sonda viva no debía aparcar el job: %+v", h.store.parkCalls)
	}
	if len(h.store.failedChunks) != 1 || h.store.failedChunks[0].reasonCode == nil || *h.store.failedChunks[0].reasonCode != "digest_exhausted_time" {
		t.Fatalf("c1 debía aislarse con digest_exhausted_time: %+v", h.store.failedChunks)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome == nil || *h.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded {
		t.Fatalf("c2 debía entregar degraded: %+v", h.store.deliverCalls)
	}
}

func TestFlow_UnknownSpendsTryAndIsCounted(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1", "c2")

	c1Calls := 0
	h.provider.digestFn = func(_ context.Context, _ int, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		if strings.Contains(in.ChunkText, "c1") {
			c1Calls++
			return nil, errors.New("error opaco sin traducir")
		}
		return defaultDigest("c2"), nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if c1Calls != 2 {
		t.Fatalf("unknown_cause.attempts=2: calls=%d", c1Calls)
	}
	if got := h.log.countMsg(flow.LogUnknownUncaught); got != 2 {
		t.Fatalf("observer debía loguear %q 2 veces, hubo %d", flow.LogUnknownUncaught, got)
	}
	if len(h.store.failedChunks) != 1 || h.store.failedChunks[0].reasonCode == nil || *h.store.failedChunks[0].reasonCode != "digest_exhausted_unknown" {
		t.Fatalf("c1 debía aislarse con digest_exhausted_unknown: %+v", h.store.failedChunks)
	}
}

func TestFlow_TimeoutWithProbeDownParks(t *testing.T) {
	h := newTestHarness(t)
	h.probeErr = errors.New("probe down")
	setupPendingChunks(h, "c1")

	h.provider.digestFn = func(_ context.Context, _ int, _ llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		return nil, context.DeadlineExceeded
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("timeout con sonda caída debe aparcar y devolver nil: %v", err)
	}
	if len(h.provider.digestCalls) != 1 {
		t.Fatalf("digestCalls = %d, quiero 1", len(h.provider.digestCalls))
	}
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 0 || h.store.parkCalls[0].reasonCode != "digest_chunk_service" {
		t.Fatalf("parkCalls = %+v, quiero phase=0 digest_chunk_service", h.store.parkCalls)
	}
	if len(h.store.failedChunks) != 0 {
		t.Fatalf("no debía aislar chunk al aparcar: %+v", h.store.failedChunks)
	}
}

// --- CA-MINT.4: Real Flow + real ollama.Provider + httptest ---

var proposeTypePattern = regexp.MustCompile(`"question_type" es SIEMPRE "([a-z_]+)"`)

type recordedOllamaCall struct {
	kind    string
	options map[string]any
}

type mockOllamaServer struct {
	mu         sync.Mutex
	loops      map[string]map[int]bool
	lengthCuts map[string]map[int]bool
	seen       map[string]int
	calls      []recordedOllamaCall
}

func (m *mockOllamaServer) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/embed" {
			_, _ = w.Write([]byte(`{"embeddings":[[1,0,0],[0,1,0],[0,0,1]]}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Prompt  string         `json:"prompt"`
			Options map[string]any `json:"options"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("body no parseable: %v", err)
		}
		kind := "ideas"
		output := `{"version":1,"main_ideas":["La fotosíntesis convierte luz en energía química."],"secondary_ideas":[]}`
		switch {
		case strings.HasPrefix(body.Prompt, "Eres un generador de preguntas"):
			kind = "propose:unknown"
			output = `{"candidates":[]}`
			if sm := proposeTypePattern.FindStringSubmatch(body.Prompt); sm != nil {
				kind = "propose:" + sm[1]
			}
			if kind == "propose:true_false" {
				output = `{"candidates":[{"version":1,"question_type":"true_false","question_text":"¿La fotosíntesis usa luz solar?","correct_answer":"true"}]}`
			}
		case strings.HasPrefix(body.Prompt, "Eres un verificador de preguntas"):
			kind, output = "verify", `{"verdict":"supported"}`
		case strings.Contains(body.Prompt, "CLASIFICAS qué tan relacionada"):
			kind, output = "score_relevance", `{"category":"central","rationale":"central"}`
		case strings.Contains(body.Prompt, "produces SOLO dos cosas"):
			kind, output = "summary", `{"version":1,"chunk_topic":"fotosíntesis","summary":"La fotosíntesis convierte luz en energía química."}`
		}
		m.mu.Lock()
		m.seen[kind]++
		n := m.seen[kind]
		m.calls = append(m.calls, recordedOllamaCall{kind: kind, options: body.Options})
		loop := m.loops[kind][n]
		lcut := m.lengthCuts[kind][n]
		m.mu.Unlock()
		if loop {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"prediction aborted, token repeat limit reached"}`))
			return
		}
		if lcut {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": `{"version":1,"trunc`, "done": true, "done_reason": "length", "eval_count": 1024,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"response": output, "done": true})
	}
}

func (m *mockOllamaServer) ofKind(kind string) []recordedOllamaCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []recordedOllamaCall
	for _, c := range m.calls {
		if c.kind == kind {
			out = append(out, c)
		}
	}
	return out
}

func runRealOllamaCase(t *testing.T, loops, lengthCuts map[string]map[int]bool) (*mockOllamaServer, *testHarness) {
	t.Helper()
	srvMock := &mockOllamaServer{loops: loops, lengthCuts: lengthCuts, seen: map[string]int{}}
	srv := httptest.NewServer(srvMock.handler(t))
	defer srv.Close()

	gen, _ := policy.Default().Assigned("material", policy.ClassGenerate)
	prov := ollama.New(ollama.Config{BaseURL: srv.URL, Model: "fake", OutputCaps: gen.OutputCaps})
	emb := ollama.NewEmbedder(ollama.EmbedConfig{BaseURL: srv.URL, Model: "fake-emb"})

	h := newTestHarness(t, func(th *testHarness, cfg *Config) {
		cfg.Provider = prov
		setupPendingChunks(th, "c1", "c2")
	})
	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process con bucle/corte no debía fallar: %v", err)
	}
	_ = emb
	return srvMock, h
}

func assertOllamaRetryOptions(t *testing.T, calls []recordedOllamaCall, wantLen int) {
	t.Helper()
	if len(calls) != wantLen {
		t.Fatalf("se esperaban %d llamadas, hubo %d", wantLen, len(calls))
	}
	if _, seeded := calls[0].options["seed"]; seeded || calls[0].options["temperature"] != float64(0) {
		t.Errorf("1ra llamada debe ir a temp=0 y sin seed: %v", calls[0].options)
	}
	if seed, ok := calls[1].options["seed"].(float64); !ok || seed != 7919 || calls[1].options["temperature"] != 0.3 {
		t.Errorf("reintento debe ir a temp=0.3 y seed=7919: %v", calls[1].options)
	}
}

func TestFlow_OllamaRepeatLoop_ProposeRetriesAndContinues(t *testing.T) {
	srv, h := runRealOllamaCase(t, map[string]map[int]bool{"propose:true_false": {1: true, 2: true}}, nil)
	assertOllamaRetryOptions(t, srv.ofKind("propose:true_false"), 3)
	if len(h.store.failedChunks) != 0 {
		t.Fatalf("bucle en propose no aísla chunk: %+v", h.store.failedChunks)
	}
	if len(h.store.savedArtifacts) != 2 || h.store.savedArtifacts[0].reasonCode == nil || *h.store.savedArtifacts[0].reasonCode != "no_candidates_quality" {
		t.Fatalf("c1 debía guardar reason_code=no_candidates_quality: %+v", h.store.savedArtifacts)
	}
}

func TestFlow_OllamaRepeatLoop_DigestIsolatesChunk(t *testing.T) {
	srv, h := runRealOllamaCase(t, map[string]map[int]bool{"summary": {1: true, 2: true}}, nil)
	assertOllamaRetryOptions(t, srv.ofKind("summary"), 3)
	if len(h.store.failedChunks) != 1 || h.store.failedChunks[0].chunkID != "c1" {
		t.Fatalf("c1 debía aislarse: %+v", h.store.failedChunks)
	}
	if *h.store.failedChunks[0].reasonCode != "digest_exhausted_quality" {
		t.Fatalf("reason_code = %q, quiero digest_exhausted_quality", *h.store.failedChunks[0].reasonCode)
	}
	if len(h.store.savedArtifacts) != 1 || h.store.savedArtifacts[0].chunkID != "c2" {
		t.Fatalf("c2 debía procesarse completo: %+v", h.store.savedArtifacts)
	}
}

func TestFlow_OllamaLengthCut_SharedBudgetAndNumPredict(t *testing.T) {
	srv, h := runRealOllamaCase(t,
		map[string]map[int]bool{"propose:true_false": {1: true}},
		map[string]map[int]bool{"propose:true_false": {2: true}},
	)
	calls := srv.ofKind("propose:true_false")
	assertOllamaRetryOptions(t, calls, 3)
	for i, c := range calls {
		if c.options["num_predict"] != float64(1024) {
			t.Errorf("llamada %d num_predict = %v, quiero 1024", i, c.options["num_predict"])
		}
	}
	if len(h.store.failedChunks) != 0 {
		t.Fatalf("no debía aislar chunk: %+v", h.store.failedChunks)
	}
}

func TestFlow_OllamaLengthCut_DigestChecksNumPredict(t *testing.T) {
	srv, h := runRealOllamaCase(t, nil, map[string]map[int]bool{"summary": {1: true, 2: true}})
	calls := srv.ofKind("summary")
	assertOllamaRetryOptions(t, calls, 3)
	for i, c := range calls {
		if c.options["num_predict"] != float64(512) {
			t.Errorf("summary %d num_predict = %v, quiero 512", i, c.options["num_predict"])
		}
	}
	if len(h.store.failedChunks) != 1 || h.store.failedChunks[0].chunkID != "c1" {
		t.Fatalf("c1 debía aislarse: %+v", h.store.failedChunks)
	}
}

func TestFlow_RetryRescuesCandidate(t *testing.T) {
	srv, h := runRealOllamaCase(t, map[string]map[int]bool{"propose:true_false": {1: true}}, nil)
	assertOllamaRetryOptions(t, srv.ofKind("propose:true_false"), 3)
	if len(h.store.failedChunks) != 0 {
		t.Fatalf("no debía aislar chunks: %+v", h.store.failedChunks)
	}
	if len(h.store.savedArtifacts) != 2 || h.store.savedArtifacts[0].reasonCode != nil || h.store.savedArtifacts[1].reasonCode != nil {
		t.Fatalf("ambos chunks debían quedar sanos (reasonCode=nil): %+v", h.store.savedArtifacts)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome != nil {
		t.Fatalf("debía entregar limpio (outcome=nil): %+v", h.store.deliverCalls)
	}
}

func TestFlow_DegradedChunkPreservedAcrossResume(t *testing.T) {
	newResumedFlow := func(t *testing.T, shared *fakeStore) *testHarness {
		t.Helper()
		return newTestHarness(t, func(th *testHarness, cfg *Config) {
			th.store = shared
			cfg.Store = shared
		})
	}

	t.Run("degraded in phase 1 then parked in score_relevance resumes degraded", func(t *testing.T) {
		h1 := newTestHarness(t)
		setupPendingChunks(h1, "c1")
		h1.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
			if in.QuestionType == "multiple_select" {
				return nil, ollama.ErrRepeatLimit
			}
			return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
		}
		h1.rel.fn = func(_ context.Context, _ int, _ llm.RelevanceRequest) (llm.RelevanceResult, error) {
			return llm.RelevanceResult{}, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
		}
		if err := h1.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if len(h1.store.parkCalls) != 1 || h1.store.parkCalls[0].reasonCode != "score_relevance_service" || len(h1.store.deliverCalls) != 0 {
			t.Fatalf("run 1 debía aparcar en score_relevance_service: park=%+v del=%+v", h1.store.parkCalls, h1.store.deliverCalls)
		}

		h2 := newResumedFlow(t, h1.store)
		if err := h2.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if len(h1.store.deliverCalls) != 1 || h1.store.deliverCalls[0].outcome == nil || *h1.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded {
			t.Fatalf("run 2 debía entregar degraded: %+v", h1.store.deliverCalls)
		}
	})

	t.Run("chunk 1 degrades then chunk 2 parks mid-phase-1 resumes degraded", func(t *testing.T) {
		h1 := newTestHarness(t)
		setupPendingChunks(h1, "c1", "c2")
		h1.provider.digestFn = func(_ context.Context, _ int, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
			if strings.Contains(in.ChunkText, "c2") {
				return nil, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
			}
			return defaultDigest("c1"), nil
		}
		h1.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
			if in.QuestionType == "multiple_select" {
				return nil, ollama.ErrRepeatLimit
			}
			return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
		}
		if err := h1.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if len(h1.store.parkCalls) != 1 || h1.store.parkCalls[0].phase != 0 || h1.store.parkCalls[0].reasonCode != "digest_chunk_service" {
			t.Fatalf("run 1 debía aparcar en fase 1: %+v", h1.store.parkCalls)
		}

		h2 := newResumedFlow(t, h1.store)
		if err := h2.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if len(h1.store.savedArtifacts) != 2 || h1.store.savedArtifacts[1].chunkID != "c2" || h1.store.savedArtifacts[1].reasonCode != nil {
			t.Fatalf("c2 debía completarse sano tras reanudar: %+v", h1.store.savedArtifacts)
		}
		if len(h1.store.deliverCalls) != 1 || h1.store.deliverCalls[0].outcome == nil || *h1.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded {
			t.Fatalf("run 2 debía entregar degraded por c1: %+v", h1.store.deliverCalls)
		}
	})

	t.Run("healthy job parked in score_relevance resumes clean", func(t *testing.T) {
		h1 := newTestHarness(t)
		setupPendingChunks(h1, "c1")
		h1.rel.fn = func(_ context.Context, _ int, _ llm.RelevanceRequest) (llm.RelevanceResult, error) {
			return llm.RelevanceResult{}, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
		}
		if err := h1.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if len(h1.store.parkCalls) != 1 || h1.store.parkCalls[0].reasonCode != "score_relevance_service" {
			t.Fatalf("run 1 debía aparcar en score_relevance_service: %+v", h1.store.parkCalls)
		}

		h2 := newResumedFlow(t, h1.store)
		if err := h2.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if len(h1.store.deliverCalls) != 1 || h1.store.deliverCalls[0].outcome != nil {
			t.Fatalf("job sano reanudado debía entregar outcome=nil: %+v", h1.store.deliverCalls)
		}
	})
}
