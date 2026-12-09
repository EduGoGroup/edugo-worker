package material

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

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

func TestFlow_VerifierRejectedIsRecorded(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1")

	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType != "multiple_choice" {
			return nil, nil
		}
		good := defaultCandidateForType("multiple_choice", in.Artifacts.MainIdeas)[0]
		good.QuestionText = "Pregunta apoyada"
		bad := defaultCandidateForType("multiple_choice", in.Artifacts.MainIdeas)[0]
		bad.QuestionText = "Pregunta sin apoyo"
		// Discardable by the consolidator (type differs from requested): must never reach the verifier.
		wrongType := defaultCandidateForType("true_false", in.Artifacts.MainIdeas)[0]
		wrongType.QuestionText = "Pregunta de otro tipo"
		return []materialpipeline.CandidatePayloadV1{good, wrongType, bad}, nil
	}
	h.provider.verifyFn = func(_ context.Context, _ int, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
		if req.Candidate.QuestionText == "Pregunta sin apoyo" {
			return llm.VerifyUnsupported, nil
		}
		return llm.VerifySupported, nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.provider.verifyCalls) != 2 {
		t.Fatalf("verifyCalls = %d, quiero 2 (0 para descartada por consolidador)", len(h.provider.verifyCalls))
	}
	if len(h.store.savedArtifacts) != 1 {
		t.Fatalf("savedArtifacts = %d, quiero 1", len(h.store.savedArtifacts))
	}
	cands := h.store.savedArtifacts[0].candidates
	if len(cands) != 2 {
		t.Fatalf("debían persistirse 2 candidatas (1 activa + 1 rechazada), got %d", len(cands))
	}
	if cands[0].Status != "" || cands[0].ReasonCode != nil {
		t.Fatalf("1ra candidata debía quedar activa: %+v", cands[0])
	}
	if cands[1].Status != "dropped_irrelevant" || cands[1].ReasonCode == nil || *cands[1].ReasonCode != string(ReasonVerifierUnsupported) {
		t.Fatalf("2da candidata debía quedar dropped_irrelevant/%q: %+v", ReasonVerifierUnsupported, cands[1])
	}
	if h.rel.calls != 1 {
		t.Fatalf("relevancia solo debía puntuar la candidata activa, calls=%d", h.rel.calls)
	}
}

func TestFlow_VerifierUndecidedPasses(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1")

	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType != "short_answer" {
			return nil, nil
		}
		return defaultCandidateForType("short_answer", in.Artifacts.MainIdeas), nil
	}
	h.provider.verifyFn = func(_ context.Context, _ int, _ llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
		return "", fmt.Errorf("%w: json inválido", llm.ErrLLMQuality)
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.provider.verifyCalls) != 2 {
		t.Fatalf("verifyCalls = %d, quiero 2", len(h.provider.verifyCalls))
	}
	if t2 := h.provider.verifyCalls[1].Temperature; t2 == nil || *t2 != 0.3 {
		t.Fatalf("2do intento del verificador debía ir a 0.3, got %v", t2)
	}
	if len(h.store.savedArtifacts) != 1 || len(h.store.savedArtifacts[0].candidates) != 1 {
		t.Fatalf("candidata sin verificar debía persistirse: %+v", h.store.savedArtifacts)
	}
	cand := h.store.savedArtifacts[0].candidates[0]
	if cand.Status != "" || cand.ReasonCode == nil || *cand.ReasonCode != "unverified_quality" {
		t.Fatalf("candidata sin verificar debía quedar activa con reason_code=unverified_quality: %+v", cand)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome != nil || h.store.deliverCalls[0].reasonCode != nil {
		t.Fatalf("D8: candidata sin verificar entrega limpio (outcome=nil, reason_code=nil): %+v", h.store.deliverCalls)
	}
}

func TestFlow_VerifierRejectsAllIsDegraded(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1", "c2")

	h.provider.digestFn = func(_ context.Context, _ int, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		if in.ChunkText == "texto c1" {
			return defaultDigest("c1"), nil
		}
		return defaultDigest("c2"), nil
	}
	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType != "short_answer" {
			return nil, nil
		}
		c := defaultCandidateForType("short_answer", in.Artifacts.MainIdeas)[0]
		if in.Artifacts.ChunkTopic == "Tema c1" {
			c2 := c
			c2.QuestionText = "¿Otra pregunta c1?"
			return []materialpipeline.CandidatePayloadV1{c, c2}, nil
		}
		return []materialpipeline.CandidatePayloadV1{c}, nil
	}
	h.provider.verifyFn = func(_ context.Context, _ int, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
		if req.Candidate.QuestionText == "¿Otra pregunta c1?" || req.Candidate.QuestionText == "¿Respuesta corta sobre Idea principal c1?" {
			return llm.VerifyUnsupported, nil
		}
		return llm.VerifySupported, nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.store.savedArtifacts) != 2 {
		t.Fatalf("savedArtifacts = %d, quiero 2", len(h.store.savedArtifacts))
	}
	c1 := h.store.savedArtifacts[0]
	if c1.reasonCode == nil || *c1.reasonCode != string(ReasonNoValidCandidates) {
		t.Fatalf("c1 reason_code = %v, quiero %q", c1.reasonCode, ReasonNoValidCandidates)
	}
	if len(c1.candidates) != 2 {
		t.Fatalf("debían persistirse las 2 rechazadas de c1, got %d", len(c1.candidates))
	}
	for i, c := range c1.candidates {
		if c.Status != "dropped_irrelevant" || c.ReasonCode == nil || *c.ReasonCode != string(ReasonVerifierUnsupported) {
			t.Fatalf("rechazada %d mal persistida: %+v", i, c)
		}
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome == nil || *h.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded {
		t.Fatalf("job debía entregar degraded: %+v", h.store.deliverCalls)
	}
}

func TestFlow_ServiceInVerifierParksWithoutSaving(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1")

	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType != "true_false" {
			return nil, nil
		}
		c1 := defaultCandidateForType("true_false", in.Artifacts.MainIdeas)[0]
		c2 := c1
		c2.QuestionText = "Segunda afirmación"
		return []materialpipeline.CandidatePayloadV1{c1, c2}, nil
	}
	h.provider.verifyFn = func(_ context.Context, call int, _ llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
		if call == 2 {
			return "", fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
		}
		return llm.VerifySupported, nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("park en verificador debe devolver nil: %v", err)
	}
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 0 || h.store.parkCalls[0].reasonCode != "verify_candidate_service" {
		t.Fatalf("debía aparcar en phase 0 con verify_candidate_service: %+v", h.store.parkCalls)
	}
	if len(h.store.savedArtifacts) != 0 {
		t.Fatalf("no debía guardar artefactos antes de aparcar: %+v", h.store.savedArtifacts)
	}
	if len(h.store.failedChunks) != 0 {
		t.Fatalf("chunk debía quedar pending: %+v", h.store.failedChunks)
	}
	_ = json.RawMessage{}
}
