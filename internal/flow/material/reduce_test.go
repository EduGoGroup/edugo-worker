package material

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
)

func strPtrTest(s string) *string { return &s }
func f64Ptr(v float64) *float64   { return &v }

func TestFlow_ServiceDownInRelevanceParks(t *testing.T) {
	h := newTestHarness(t)
	h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	h.store.candidates = []m2m.CandidateRecord{
		makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1"),
		makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", nil, "idea 2"),
		makeCandidateRecord("c3", "ch1", 2, "short_answer", "p3", nil, "idea 3"),
		makeCandidateRecord("c4", "ch1", 3, "short_answer", "p4", nil, "idea 4"),
	}

	var scoreSnapshotAtPark []*float64
	h.store.onPark = func(_ context.Context, _ int16, _ string) error {
		for _, c := range h.store.candidates {
			scoreSnapshotAtPark = append(scoreSnapshotAtPark, c.Score)
		}
		return nil
	}
	h.rel.fn = func(_ context.Context, _ int, req llm.RelevanceRequest) (llm.RelevanceResult, error) {
		if req.QuestionText == "p3" {
			return llm.RelevanceResult{}, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
		}
		return llm.RelevanceResult{Score: 0.9}, nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("park en relevancia debe devolver nil: %v", err)
	}
	if h.rel.calls != 3 {
		t.Fatalf("no debe llamar ScoreRelevance para c4 tras caer en c3: calls=%d, quiero 3", h.rel.calls)
	}
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].reasonCode != "score_relevance_service" {
		t.Fatalf("debía aparcar con score_relevance_service: %+v", h.store.parkCalls)
	}
	if len(scoreSnapshotAtPark) != 4 || scoreSnapshotAtPark[0] == nil || scoreSnapshotAtPark[1] == nil || scoreSnapshotAtPark[2] != nil || scoreSnapshotAtPark[3] != nil {
		t.Fatalf("k-1 scores debían persistirse ANTES de ParkJob: %v", scoreSnapshotAtPark)
	}
	if len(h.store.deliverCalls) != 0 {
		t.Fatalf("no debía entregar al aparcar: %+v", h.store.deliverCalls)
	}
}

func TestFlow_ResumeFromRelevance(t *testing.T) {
	h := newTestHarness(t)
	h.store.job = &m2m.PipelineJob{
		JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
		WaitingOn: strPtrTest(m2m.WaitingOnService), ReasonCode: strPtrTest("score_relevance_service"),
	}
	c1 := makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.85), "idea 1")
	c1.Embedding = []byte(`[1,0,0,0]`)
	c2 := makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", f64Ptr(0.85), "idea 2")
	c2.Embedding = []byte(`[0,1,0,0]`)
	c3 := makeCandidateRecord("c3", "ch1", 2, "short_answer", "p3", nil, "idea 3")
	c3.Embedding = []byte(`[0,0,1,0]`)
	c4 := makeCandidateRecord("c4", "ch1", 3, "short_answer", "p4", nil, "idea 4")
	c4.Embedding = []byte(`[0,0,0,1]`)
	h.store.candidates = []m2m.CandidateRecord{c1, c2, c3, c4}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.provider.digestCalls) != 0 || len(h.provider.proposeCalls) != 0 || len(h.provider.verifyCalls) != 0 {
		t.Fatalf("reanudación fase 2 no debe tocar fase 1")
	}
	if h.embedder.calls != 0 || h.pair.calls != 0 {
		t.Fatalf("reanudación desde score_relevance_service no debe correr dedupe (embed=%d, pair=%d)", h.embedder.calls, h.pair.calls)
	}
	if h.rel.calls != 2 {
		t.Fatalf("solo debían puntuarse c3 y c4 (0 llamadas para c1, c2), calls=%d", h.rel.calls)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].reasonCode != nil {
		t.Fatalf("entrega tras reanudar debía limpiar reason_code: %+v", h.store.deliverCalls)
	}
}

func TestFlow_ResumeWithoutStepUsesScores(t *testing.T) {
	t.Run("shutdown con score parcial salta a relevance", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{
			JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
			ReasonCode: strPtrTest("shutdown"),
		}
		h.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.9), "idea 1"),
			makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", nil, "idea 2"),
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}
		if len(h.provider.digestCalls) != 0 || len(h.provider.proposeCalls) != 0 || len(h.provider.verifyCalls) != 0 || h.embedder.calls != 0 || h.pair.calls != 0 {
			t.Fatalf("con Score != nil debía saltar directo a relevance")
		}
		if h.rel.calls != 1 {
			t.Fatalf("solo p2 debía puntuarse, rel.calls=%d", h.rel.calls)
		}
		if len(h.store.deliverCalls) != 1 {
			t.Fatalf("debía entregar: %+v", h.store.deliverCalls)
		}
	})

	t.Run("sin reason_code ni scores corre dedupe primero", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
		h.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "open_ended", "explica el ciclo del agua", nil, "idea 1"),
			makeCandidateRecord("c2", "ch1", 1, "open_ended", "como influye la presion atmosferica", nil, "idea 2"),
		}
		h.embedder.fn = func(_ context.Context, _ []string) ([][]float32, error) {
			return [][]float32{{1, 0}, {1, 1}}, nil
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}
		if h.embedder.calls != 1 || h.pair.calls != 1 {
			t.Fatalf("sin scores debía correr dedupe (embed=%d, pair=%d)", h.embedder.calls, h.pair.calls)
		}
		if len(h.store.deliverCalls) != 1 {
			t.Fatalf("debía entregar: %+v", h.store.deliverCalls)
		}
	})

	t.Run("embed_service viejo pero con Score != nil no retrocede", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{
			JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
			ReasonCode: strPtrTest("embed_service"),
		}
		h.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.9), "idea 1"),
			makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", nil, "idea 2"),
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}
		if h.embedder.calls != 0 || h.pair.calls != 0 {
			t.Fatalf("no debía retroceder detrás de scores guardados (embed=%d, pair=%d)", h.embedder.calls, h.pair.calls)
		}
		if h.rel.calls != 1 {
			t.Fatalf("solo c2 debía puntuarse, rel.calls=%d", h.rel.calls)
		}
	})
}

func TestFlow_JudgeTimeoutLeavesPairUndecided(t *testing.T) {
	h := newTestHarness(t)
	h.probeErr = nil
	h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	c1 := makeCandidateRecord("c1", "ch1", 0, "open_ended", "explica la mitosis", nil, "idea 1")
	c1.Embedding = []byte(`[1,0]`)
	c2 := makeCandidateRecord("c2", "ch1", 1, "open_ended", "describe division celular", nil, "idea 2")
	c2.Embedding = []byte(`[1,1]`)
	h.store.candidates = []m2m.CandidateRecord{c1, c2}

	h.pair.fn = func(_ context.Context, _ int, _ llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
		return llm.ReviewResult{}, context.DeadlineExceeded
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("timeout del juez con sonda viva no debe abortar: %v", err)
	}
	if h.pair.calls != 2 {
		t.Fatalf("pair.calls = %d, quiero 2", h.pair.calls)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome != nil {
		t.Fatalf("D2: par sin decidir en dedupe entrega limpio (outcome=nil): %+v", h.store.deliverCalls)
	}
	_ = reduce.Config{}
}

func TestFlow_RealZeroSelectedFails(t *testing.T) {
	h := newTestHarness(t)
	h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	// Todas quedan bajo el umbral de relevancia (0.1 < 0.4) -> 0 seleccionadas reales.
	h.store.candidates = []m2m.CandidateRecord{
		makeCandidateRecord("c1", "ch1", 0, "short_answer", "irrelevante 1", nil, "idea 1"),
		makeCandidateRecord("c2", "ch1", 1, "short_answer", "irrelevante 2", nil, "idea 2"),
	}
	h.rel.fn = func(_ context.Context, _ int, _ llm.RelevanceRequest) (llm.RelevanceResult, error) {
		return llm.RelevanceResult{Score: 0.1}, nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("zero selected debe cerrar el job sin error al consumer: %v", err)
	}
	if len(h.store.deliverCalls) != 0 {
		t.Fatalf("con 0 seleccionadas no debe llamar a DeliverJob: %+v", h.store.deliverCalls)
	}
	if len(h.store.failCalls) != 1 {
		t.Fatalf("debía llamar FailJob una vez, got %d", len(h.store.failCalls))
	}
	fc := h.store.failCalls[0]
	if fc.reasonCode == nil || *fc.reasonCode != string(ReasonNoSelected) {
		t.Fatalf("reason_code = %v, quiero %q", fc.reasonCode, ReasonNoSelected)
	}
	if !strings.HasPrefix(fc.lastError, jobReasonNoSelected) {
		t.Fatalf("last_error = %q, debe iniciar con %q", fc.lastError, jobReasonNoSelected)
	}
}

func TestFlow_Deliver422FailsWithDraftRejected(t *testing.T) {
	h := newTestHarness(t)
	h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	h.store.candidates = []m2m.CandidateRecord{
		makeCandidateRecord("c1", "ch1", 0, "short_answer", "pregunta valida", nil, "idea 1"),
	}
	h.store.deliverErr = fmt.Errorf("%w: pipeline status 422: schema mismatch", m2m.ErrLearningPermanent)

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("deliver 422 debe cerrar el job como failed y devolver nil: %v", err)
	}
	if len(h.store.failCalls) != 1 {
		t.Fatalf("debía llamar FailJob una vez, got %d", len(h.store.failCalls))
	}
	fc := h.store.failCalls[0]
	if fc.reasonCode == nil || *fc.reasonCode != "draft_rejected_data" {
		t.Fatalf("reason_code = %v, quiero draft_rejected_data", fc.reasonCode)
	}
	if !strings.HasPrefix(fc.lastError, jobReasonDraftRejected) {
		t.Fatalf("last_error = %q, debe iniciar con %q", fc.lastError, jobReasonDraftRejected)
	}
}
