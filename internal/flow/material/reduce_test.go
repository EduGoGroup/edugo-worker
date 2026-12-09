package material

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
)

func strPtrTest(s string) *string { return &s }
func f64Ptr(v float64) *float64   { return &v }
func parkedPhase2Job(reason string) *m2m.PipelineJob {
	return &m2m.PipelineJob{
		JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
		WaitingOn: strPtrTest(m2m.WaitingOnService), ReasonCode: strPtrTest(reason),
	}
}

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
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 1 || h.store.parkCalls[0].reasonCode != "score_relevance_service" {
		t.Fatalf("debía aparcar en phase=1 con score_relevance_service: %+v", h.store.parkCalls)
	}
	if len(scoreSnapshotAtPark) != 4 || scoreSnapshotAtPark[0] == nil || scoreSnapshotAtPark[1] == nil || scoreSnapshotAtPark[2] != nil || scoreSnapshotAtPark[3] != nil {
		t.Fatalf("k-1 scores debían persistirse ANTES de ParkJob: %v", scoreSnapshotAtPark)
	}
	if len(h.store.deliverCalls) != 0 {
		t.Fatalf("no debía entregar al aparcar: %+v", h.store.deliverCalls)
	}
}

func TestFlow_ResumeFromRelevance(t *testing.T) {
	t.Run("partial scores skip dedupe even with gray-zone and missing embeddings", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = parkedPhase2Job("score_relevance_service")
		c1 := makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.85), "idea 1")
		c1.Embedding = []byte(`[1,0,0,0]`)
		c2 := makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", f64Ptr(0.85), "idea 2")
		c2.Embedding = []byte(`[4,3,0,0]`)
		h.store.candidates = []m2m.CandidateRecord{
			c1, c2,
			makeCandidateRecord("c3", "ch1", 2, "short_answer", "p3", nil, "idea 3"),
			makeCandidateRecord("c4", "ch1", 3, "short_answer", "p4", nil, "idea 4"),
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}
		if len(h.provider.digestCalls) != 0 || len(h.provider.proposeCalls) != 0 || len(h.provider.verifyCalls) != 0 ||
			h.embedder.calls != 0 || h.pair.calls != 0 {
			t.Fatalf("reanudación desde score_relevance_service no debe tocar fase 1 ni dedupe (embed=%d, pair=%d)", h.embedder.calls, h.pair.calls)
		}
		if h.rel.calls != 2 || len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].reasonCode != nil {
			t.Fatalf("debía puntuar solo c3/c4 y entregar con reasonCode=nil: rel=%d del=%+v", h.rel.calls, h.store.deliverCalls)
		}
	})

	t.Run("score_relevance_service with zero scored candidates skips dedupe", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = parkedPhase2Job("score_relevance_service")
		h.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1"),
			makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", nil, "idea 2"),
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}
		if h.embedder.calls != 0 || h.pair.calls != 0 || h.rel.calls != 2 || len(h.store.deliverCalls) != 1 {
			t.Fatalf("puntero score_relevance_service debía saltar dedupe y puntuar 2: emb=%d pair=%d rel=%d del=%+v",
				h.embedder.calls, h.pair.calls, h.rel.calls, h.store.deliverCalls)
		}
	})
}

func TestFlow_ResumeFromEmbedOrJudgeServiceRunsDedupe(t *testing.T) {
	for _, rc := range []string{"embed_service", "judge_pair_service"} {
		t.Run(rc, func(t *testing.T) {
			h := newTestHarness(t)
			h.store.job = parkedPhase2Job(rc)
			h.store.candidates = []m2m.CandidateRecord{
				makeCandidateRecord("c1", "ch1", 0, "open_ended", "explica la mitosis", nil, "idea 1"),
				makeCandidateRecord("c2", "ch1", 1, "open_ended", "describe division celular", nil, "idea 2"),
			}
			h.embedder.fn = func(_ context.Context, _ []string) ([][]float32, error) {
				return [][]float32{{1, 0, 0, 0}, {4, 3, 0, 0}}, nil
			}
			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("Process falló: %v", err)
			}
			if h.embedder.calls != 1 || h.pair.calls != 1 || h.rel.calls != 2 || len(h.store.deliverCalls) != 1 {
				t.Fatalf("reanudar desde %s debía correr dedupe+relevance+deliver: emb=%d pair=%d rel=%d del=%+v",
					rc, h.embedder.calls, h.pair.calls, h.rel.calls, h.store.deliverCalls)
			}
		})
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
	// All candidates fall below the relevance threshold (0.1 < 0.4) -> 0 actually selected.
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
	if fc.phase != 1 {
		t.Fatalf("phase = %d, quiero 1 (B1)", fc.phase)
	}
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
	if fc.phase != 1 {
		t.Fatalf("phase = %d, quiero 1 (B1)", fc.phase)
	}
	if fc.reasonCode == nil || *fc.reasonCode != "draft_rejected_data" {
		t.Fatalf("reason_code = %v, quiero draft_rejected_data", fc.reasonCode)
	}
	if !strings.HasPrefix(fc.lastError, jobReasonDraftRejected) {
		t.Fatalf("last_error = %q, debe iniciar con %q", fc.lastError, jobReasonDraftRejected)
	}
}

func TestFlow_ResumeFromDeliverServiceWithFewerThanTargetSelected(t *testing.T) {
	h := newTestHarness(t)
	h.flow.cfg.Reduce.TargetQuestionsDefault = 20
	h.store.job = parkedPhase2Job("deliver_service")
	for i := 0; i < 4; i++ {
		c := makeCandidateRecord(fmt.Sprintf("c%d", i+1), "ch1", i, "short_answer", fmt.Sprintf("p%d", i+1), f64Ptr(0.9), fmt.Sprintf("idea %d", i+1))
		c.Status = "selected"
		h.store.candidates = append(h.store.candidates, c)
	}
	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.provider.digestCalls) != 0 || len(h.provider.proposeCalls) != 0 || len(h.provider.verifyCalls) != 0 ||
		h.embedder.calls != 0 || h.pair.calls != 0 || h.rel.calls != 0 || len(h.store.failCalls) != 0 {
		t.Fatalf("reanudación desde deliver_service debe hacer 0 llamadas LLM y 0 fallos: fail=%+v", h.store.failCalls)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome != nil || h.store.deliverCalls[0].reasonCode != nil {
		t.Fatalf("debía entregar limpio con reason_code=nil: %+v", h.store.deliverCalls)
	}
}

func TestFlow_ResumeFromSelectService(t *testing.T) {
	h := newTestHarness(t)
	h.flow.cfg.Reduce.TargetQuestionsDefault = 20
	h.store.job = parkedPhase2Job("select_service")
	for i := 0; i < 4; i++ {
		h.store.candidates = append(h.store.candidates,
			makeCandidateRecord(fmt.Sprintf("c%d", i+1), "ch1", i, "short_answer", fmt.Sprintf("p%d", i+1), f64Ptr(0.9), fmt.Sprintf("idea %d", i+1)))
	}
	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.provider.digestCalls) != 0 || len(h.provider.proposeCalls) != 0 || len(h.provider.verifyCalls) != 0 ||
		h.embedder.calls != 0 || h.pair.calls != 0 || h.rel.calls != 0 || len(h.store.failCalls) != 0 {
		t.Fatalf("reanudación desde select_service debe hacer 0 llamadas LLM y 0 fallos: fail=%+v", h.store.failCalls)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome != nil || h.store.deliverCalls[0].reasonCode != nil {
		t.Fatalf("debía entregar limpio: %+v", h.store.deliverCalls)
	}
	for _, c := range h.store.candidates {
		if c.Status != "selected" {
			t.Fatalf("candidata %s debía quedar selected, got %s", c.ID, c.Status)
		}
	}
}

func TestFlow_UnscoredCandidateMarksJobDegraded(t *testing.T) {
	h := newTestHarness(t)
	h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	h.store.candidates = []m2m.CandidateRecord{
		makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1"),
		makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", nil, "idea 2"),
	}
	h.rel.fn = func(_ context.Context, _ int, req llm.RelevanceRequest) (llm.RelevanceResult, error) {
		if req.QuestionText == "p1" {
			return llm.RelevanceResult{}, ollama.ErrRepeatLimit
		}
		return llm.RelevanceResult{Score: 0.9}, nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if h.rel.calls != 3 {
		t.Fatalf("rel.calls = %d, quiero 3 (2 en p1 + 1 en p2)", h.rel.calls)
	}
	if len(h.store.deliverCalls) != 1 {
		t.Fatalf("deliverCalls = %d, quiero 1", len(h.store.deliverCalls))
	}
	del := h.store.deliverCalls[0]
	if del.outcome == nil || *del.outcome != m2m.JobOutcomeDegraded || del.reasonCode != nil {
		t.Fatalf("debía entregar degraded con reasonCode=nil: %+v", del)
	}
}

func TestFlow_ResumedAfterFailedChunkMarksJobDegraded(t *testing.T) {
	h := newTestHarness(t)
	h.store.job = &m2m.PipelineJob{
		JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
		WaitingOn: strPtrTest(m2m.WaitingOnService), ReasonCode: strPtrTest("score_relevance_service"),
		ChunkCounts: map[string]int{"done": 1, "failed": 1},
	}
	h.store.candidates = []m2m.CandidateRecord{
		makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.9), "idea 1"),
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.store.deliverCalls) != 1 {
		t.Fatalf("deliverCalls = %d, quiero 1", len(h.store.deliverCalls))
	}
	del := h.store.deliverCalls[0]
	if del.outcome == nil || *del.outcome != m2m.JobOutcomeDegraded || del.reasonCode != nil {
		t.Fatalf("chunk fallido previo debe entregar degraded con reasonCode=nil: %+v", del)
	}
}

func TestFlow_FailInPhase2ThenRetryDelivers(t *testing.T) {
	h1 := newTestHarness(t)
	h1.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	h1.store.candidates = []m2m.CandidateRecord{
		makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1"),
		makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", nil, "idea 2"),
	}
	h1.embedder.fn = func(_ context.Context, _ []string) ([][]float32, error) {
		return [][]float32{{1, 0, 0, 0}}, nil // mismatched vector count -> CauseQuality
	}
	if err := h1.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if len(h1.store.failCalls) != 1 || h1.store.failCalls[0].phase != 1 ||
		h1.store.failCalls[0].reasonCode == nil || *h1.store.failCalls[0].reasonCode != "embed_exhausted_quality" {
		t.Fatalf("run 1 debía fallar en phase=1 con embed_exhausted_quality: %+v", h1.store.failCalls)
	}
	if h1.store.job.Status != "failed" || h1.store.job.Phase != 1 {
		t.Fatalf("job tras fallo = (%s, phase=%d), quiero (failed, 1)", h1.store.job.Status, h1.store.job.Phase)
	}

	h1.store.retryFailedJob()
	h2 := newTestHarness(t, func(th *testHarness, cfg *Config) {
		th.store = h1.store
		cfg.Store = h1.store
	})
	if err := h2.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("run 2 tras retry: %v", err)
	}
	if len(h1.store.deliverCalls) != 1 || h1.store.job.Status != "done" || h1.store.job.Phase != 2 {
		t.Fatalf("tras retry debía entregar done/phase=2: del=%+v status=%s phase=%d",
			h1.store.deliverCalls, h1.store.job.Status, h1.store.job.Phase)
	}
}

func TestFlow_Deliver409LogsConflictAndNotDelivered(t *testing.T) {
	t.Run("processing without assessment_id fails with draft_rejected_data", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 2}
		h.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.9), "idea 1"),
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("409 en DeliverJob debe devolver nil: %v", err)
		}
		if len(h.store.deliverCalls) != 0 || h.store.deliverAttempts != 1 {
			t.Fatalf("deliverCalls=%d attempts=%d (esperado 0/1)", len(h.store.deliverCalls), h.store.deliverAttempts)
		}
		if len(h.store.failCalls) != 1 || h.store.failCalls[0].phase != 1 ||
			h.store.failCalls[0].reasonCode == nil || *h.store.failCalls[0].reasonCode != "draft_rejected_data" {
			t.Fatalf("debía cerrar failed en phase=1 con draft_rejected_data: %+v", h.store.failCalls)
		}
		if got := h.log.countMsg("fase 2 completa: draft entregado"); got != 0 {
			t.Fatalf("no debía loguear draft entregado tras 409, got %d", got)
		}
	})

	t.Run("already done logs conflict and does not fail", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
		h.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.9), "idea 1"),
		}
		h.store.deliverErr = m2m.ErrPipelineConflict
		h.store.onGetJob = func(_ context.Context, call int, cur *m2m.PipelineJob) (*m2m.PipelineJob, error) {
			if call >= 3 {
				return &m2m.PipelineJob{
					JobID: "job-1", MaterialID: "mat-1", Status: "done", Phase: 2, AssessmentID: strPtrTest("a-other"),
				}, nil
			}
			return cur, nil
		}
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("409 sobre job ya done debe devolver nil: %v", err)
		}
		if len(h.store.deliverCalls) != 0 || h.store.deliverAttempts != 1 || len(h.store.failCalls) != 0 {
			t.Fatalf("deliver=%d attempts=%d fail=%d (esperado 0/1/0)", len(h.store.deliverCalls), h.store.deliverAttempts, len(h.store.failCalls))
		}
		if got := h.log.countMsg("entrega omitida por conflicto de estado (409)"); got != 1 {
			t.Fatalf("log de conflicto 409 = %d, quiero 1", got)
		}
		if got := h.log.countMsg("fase 2 completa: draft entregado"); got != 0 {
			t.Fatalf("no debía loguear draft entregado tras 409, got %d", got)
		}
	})
}

func TestFlow_ResolvePhase2ListCandidates503PreservesParkReason(t *testing.T) {
	t.Run("embed_service preserved on 503 then resumes full phase 2", func(t *testing.T) {
		h1 := newTestHarness(t)
		h1.store.job = parkedPhase2Job("embed_service")
		h1.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1"),
			makeCandidateRecord("c2", "ch1", 1, "short_answer", "p2", nil, "idea 2"),
		}
		h1.store.listCandidatesErr = fmt.Errorf("pipeline status 503: unavailable")
		if err := h1.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if len(h1.store.parkCalls) != 1 || h1.store.parkCalls[0].phase != 1 || h1.store.parkCalls[0].reasonCode != "embed_service" {
			t.Fatalf("debía preservar embed_service en phase=1: %+v", h1.store.parkCalls)
		}

		h1.store.listCandidatesErr = nil
		h2 := newTestHarness(t, func(th *testHarness, cfg *Config) { th.store, cfg.Store = h1.store, h1.store })
		if err := h2.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if h2.embedder.calls != 1 || h2.rel.calls != 2 || len(h1.store.failCalls) != 0 || len(h1.store.deliverCalls) != 1 {
			t.Fatalf("reanudar tras 503 debía correr dedupe+relevance+select+deliver: emb=%d rel=%d fail=%+v del=%+v",
				h2.embedder.calls, h2.rel.calls, h1.store.failCalls, h1.store.deliverCalls)
		}
	})

	t.Run("shutdown preserved on 503", func(t *testing.T) {
		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{
			JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1,
			ReasonCode: strPtrTest("shutdown"),
		}
		h.store.listCandidatesErr = fmt.Errorf("pipeline status 503: unavailable")
		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process: %v", err)
		}
		if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 1 || h.store.parkCalls[0].reasonCode != "shutdown" {
			t.Fatalf("debía preservar shutdown en phase=1: %+v", h.store.parkCalls)
		}
	})
}

func TestFlow_HandleReduceErrorUsesClosedVocabularyReasons(t *testing.T) {
	reasons := newTestHarness(t).engine.Reasons()
	perm400 := fmt.Errorf("%w: bad request (400)", m2m.ErrLearningPermanent)
	cases := []struct {
		name     string
		setup    func(*testHarness)
		wantCode string
	}{
		{
			name: "dedupe list error -> dedupe_rejected_data",
			setup: func(h *testHarness) {
				h.store.listCandidatesErr = perm400
				setupPendingChunks(h, "c1")
			},
			wantCode: string(ReasonDedupeRejectedData),
		},
		{
			name: "relevance update error -> relevance_rejected_data",
			setup: func(h *testHarness) {
				h.store.job = parkedPhase2Job("score_relevance_service")
				h.store.candidates = []m2m.CandidateRecord{
					makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", nil, "idea 1"),
				}
				h.store.updateCandidatesErr = perm400
			},
			wantCode: string(ReasonRelevanceRejectedData),
		},
		{
			name: "quality update error -> quality_rejected_data",
			setup: func(h *testHarness) {
				h.store.job = parkedPhase2Job("select_service")
				h.store.candidates = []m2m.CandidateRecord{
					{ID: "c1", ChunkID: "ch1", ChunkSequence: 0, Payload: []byte(`{}`), Status: "candidate", Score: f64Ptr(0.9)},
				}
				h.store.updateCandidatesErr = perm400
			},
			wantCode: string(ReasonQualityRejectedData),
		},
		{
			name: "resolve list error -> list_candidates_rejected_data",
			setup: func(h *testHarness) {
				h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
				h.store.listCandidatesErr = perm400
			},
			wantCode: string(ReasonListCandidatesRejectedData),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !slices.Contains(reasons, flow.Reason(tc.wantCode)) {
				t.Fatalf("wantCode %q no está en Engine.Reasons()", tc.wantCode)
			}
			h := newTestHarness(t)
			tc.setup(h)
			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("Process falló: %v", err)
			}
			if len(h.store.failCalls) != 1 || h.store.failCalls[0].phase != 1 ||
				h.store.failCalls[0].reasonCode == nil || *h.store.failCalls[0].reasonCode != tc.wantCode {
				t.Fatalf("failCalls = %+v, quiero phase=1 reason_code=%q", h.store.failCalls, tc.wantCode)
			}
		})
	}
}

func TestFlow_PreDeliverRefreshPicksUpDegradedChunks(t *testing.T) {
	h := newTestHarness(t)
	h.store.candidates = []m2m.CandidateRecord{makeCandidateRecord("c1", "ch1", 0, "short_answer", "p1", f64Ptr(0.9), "idea 1")}
	h.store.onGetJob = func(_ context.Context, call int, _ *m2m.PipelineJob) (*m2m.PipelineJob, error) {
		degraded := 0
		if call >= 2 {
			degraded = 1
		}
		return &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1, ChunkCounts: map[string]int{"done": 1}, ChunksDegraded: degraded}, nil
	}
	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome == nil || *h.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded {
		t.Fatalf("pre-deliver refresh debía propagar ChunksDegraded=1 a outcome=degraded: %+v", h.store.deliverCalls)
	}
}
