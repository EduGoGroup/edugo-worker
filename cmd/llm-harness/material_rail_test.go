package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

const (
	testRailPDF     = "testdata/material/ciclo_del_agua.pdf"
	testRailLongPDF = "testdata/material/fotosintesis.pdf" // da más de un trozo
)

// oneHotEmbedder da a cada texto un vector ortogonal a los demás: el coseno es 0 y
// el escalón de significado decide «no duplicadas» sin llamar al juez.
type oneHotEmbedder struct{ next int }

func (e *oneHotEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, 256)
		v[e.next%256] = 1
		e.next++
		out[i] = v
	}
	return out, nil
}

// Enunciados sin letras en común entre sí, para que el escalón de letras no los junte.
var fakeQuestions = []string{
	"¿Qué proceso convierte el agua líquida en vapor?",
	"Nombra dos lugares donde se acumula nieve durante años.",
	"¿Por qué llueve cuando las nubes se enfrían?",
	"Explica cómo vuelve el río al océano.",
	"¿Cuánta energía solar recibe un lago grande?",
	"Describe la infiltración bajo tierra firme.",
}

// workingModel es un proveedor de mentira que hace bien su trabajo: lee cada trozo y, de
// las cinco llamadas de «preguntar», tres devuelven una candidata válida de su tipo y las
// dos de opciones devuelven la lista vacía.
func workingModel() *fakeModel {
	var n atomic.Int64
	return &fakeModel{
		digest: func(llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
			return &llm.DigestChunkResult{
				Artifacts: materialpipeline.ChunkArtifactsV1{Version: 1, MainIdeas: []string{"idea uno", "idea dos"}, ChunkTopic: "el agua"},
				Summary:   "Resumen corto del trozo.",
			}, nil
		},
		propose: func(in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
			q := func() string { return fakeQuestions[int(n.Add(1)-1)%len(fakeQuestions)] }
			switch in.QuestionType {
			case "short_answer":
				return []materialpipeline.CandidatePayloadV1{{Version: 1, QuestionType: "short_answer", QuestionText: q(), CorrectAnswer: json.RawMessage(`"evaporación"`), SourceIdeas: in.Artifacts.MainIdeas[:1]}}, nil
			case "true_false":
				return []materialpipeline.CandidatePayloadV1{{Version: 1, QuestionType: "true_false", QuestionText: q(), CorrectAnswer: json.RawMessage(`"true"`), SourceIdeas: in.Artifacts.MainIdeas[1:]}}, nil
			case "open_ended":
				return []materialpipeline.CandidatePayloadV1{{Version: 1, QuestionType: "open_ended", QuestionText: q(), SourceIdeas: in.Artifacts.MainIdeas}}, nil
			}
			return []materialpipeline.CandidatePayloadV1{}, nil
		},
	}
}

func testDeps(model railModel) railDeps {
	return railDeps{
		model:    model,
		embedder: &oneHotEmbedder{},
		cfg:      (&config.Config{}).GetMaterialPipelineConfigWithDefaults(),
		log:      quietLog(),
	}
}

func prepareTestCase(t *testing.T) preparedCase { return prepareTestPDF(t, testRailPDF) }

func prepareTestPDF(t *testing.T, pdfPath string) preparedCase {
	t.Helper()
	cfg := (&config.Config{}).GetMaterialPipelineConfigWithDefaults()
	cases, err := prepareMaterialCases([]materialCase{{ID: "caso", PDF: pdfPath}}, chunkConfigFrom(cfg), quietLog())
	if err != nil {
		t.Fatalf("preparando el caso: %v", err)
	}
	return cases[0]
}

// saveCaseRun guarda la corrida como lo hace el modo y comprueba que el fichero queda.
func saveCaseRun(t *testing.T, run materialCaseRun) {
	t.Helper()
	path, err := writeRun(t.TempDir(), runInfo{Mode: "material", Model: "fake"}, materialRunData{Cases: []materialCaseRun{run}})
	if err != nil {
		t.Fatalf("la corrida no se pudo guardar: %v", err)
	}
	if st, err := os.Stat(path); err != nil || st.Size() == 0 {
		t.Fatalf("la corrida guardada no está o está vacía: %v", err)
	}
}

func TestRail_ProcessOverMemoryStore(t *testing.T) {
	c := prepareTestCase(t)
	run := runMaterialCase(context.Background(), testDeps(workingModel()), c)

	if run.Outcome != outcomeComplete || len(run.Attempts) != 1 || run.Attempts[0].Error != "" {
		t.Fatalf("desenlace %q con entregas %+v (se espera completo a la primera)", run.Outcome, run.Attempts)
	}
	if run.JobStatus != storeStatusDone || run.JobPhase != 2 {
		t.Fatalf("job en %s fase %d (se espera done fase 2)", run.JobStatus, run.JobPhase)
	}
	g := run.Metrics.Generation
	if g.Chunks == 0 || g.Chunks != c.ExpectedChunks || len(run.Chunks) != g.Chunks {
		t.Fatalf("trozos: %d (esperados %d)", g.Chunks, c.ExpectedChunks)
	}
	if g.ProposedTotal != 3*g.Chunks || len(run.Candidates) != g.ProposedTotal || g.ChunksWithoutOpenEnded != 0 {
		t.Fatalf("candidatas: propuestas %d, guardadas %d, trozos sin abierta %d", g.ProposedTotal, len(run.Candidates), g.ChunksWithoutOpenEnded)
	}
	p := run.Passes
	if len(p.Dedupe) != 1 || len(p.Relevance) != 1 || len(p.Quality) != 1 || len(p.Selection) != 1 {
		t.Fatalf("informes de las pasadas: %d/%d/%d/%d (se espera uno de cada una)", len(p.Dedupe), len(p.Relevance), len(p.Quality), len(p.Selection))
	}
	d := run.Metrics.Draft
	if d.Selected == 0 || d.Selected != len(d.Questions) || d.Target != 20 || !d.SelectionRan {
		t.Fatalf("borrador: %+v", d)
	}
	cost := run.Metrics.Cost
	if cost.Digest.Calls != g.Chunks || cost.Propose.Calls != 5*g.Chunks || cost.Relevance.Calls != g.ProposedTotal || cost.Redeliveries != 0 {
		t.Fatalf("coste: %+v", cost)
	}
	if pm := run.Metrics.Propose; pm.ChunksWithoutProposed != 0 || pm.ChunksWithoutStored != 0 || len(pm.ExhaustedByType) != 0 {
		t.Fatalf("cuentas de «preguntar» por tipo: %+v", pm)
	}
	if run.Metrics.Support.CandidatesAllTrue != len(run.Candidates) {
		t.Fatalf("source_ideas: %+v (todas eran ideas dadas)", run.Metrics.Support)
	}
	saveCaseRun(t, run)
}

func TestRail_InvalidModelOutputIsData(t *testing.T) {
	model := workingModel()
	model.propose = func(llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		return nil, fmt.Errorf("%w: JSON sin cierre", llm.ErrLLMQuality)
	}
	run := runMaterialCase(context.Background(), testDeps(model), prepareTestCase(t))

	// Una salida rota no es un fallo del arnés: el caso termina, sin borrador, y se guarda.
	if run.Outcome != outcomeNoDraft || len(run.Attempts) != 1 {
		t.Fatalf("desenlace %q con %d entregas (se espera sin borrador, sin reentrega)", run.Outcome, len(run.Attempts))
	}
	cost := run.Metrics.Cost
	chunks := run.Metrics.Generation.Chunks
	// El procesador reintenta una vez por calidad cada tipo de cada trozo: diez llamadas
	// por trozo, todas inválidas, y los cinco tipos agotados en todos los trozos.
	if cost.Propose.Calls != 10*chunks || cost.Propose.InvalidOutputs != 10*chunks || cost.Propose.QualityRetries != 5*chunks {
		t.Fatalf("cuentas de «preguntar»: %+v con %d trozos", cost.Propose, chunks)
	}
	pm := run.Metrics.Propose
	if pm.ChunksWithoutProposed != chunks || pm.ChunksWithoutStored != chunks || len(pm.ExhaustedByType) != 5 {
		t.Fatalf("cuentas por tipo: %+v con %d trozos", pm, chunks)
	}
	for qt, n := range pm.ExhaustedByType {
		if n != chunks {
			t.Fatalf("el tipo %s se agotó en %d trozos de %d", qt, n, chunks)
		}
	}
	if len(run.Candidates) != 0 || run.Metrics.Draft.Selected != 0 {
		t.Fatalf("no debería haber candidatas: %d", len(run.Candidates))
	}
	saveCaseRun(t, run)
}

// Un bucle de repetición en un tipo de la propuesta de un trozo no corta el riel
// (HU-IA.9) ni se lleva a los otros tipos del trozo (HU-WORKER.5).
func TestRail_RepeatLoopChunkEndsRail(t *testing.T) {
	model := workingModel()
	okPropose := model.propose
	calls := 0
	model.propose = func(in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType == "true_false" {
			calls++
			if calls <= 2 { // el primer trozo: la llamada y su reintento
				return nil, fmt.Errorf("proponiendo: %w", ollama.ErrRepeatLimit)
			}
		}
		return okPropose(in)
	}
	c := prepareTestPDF(t, testRailLongPDF)
	if c.ExpectedChunks < 2 {
		t.Fatalf("el PDF de prueba da %d trozo: hace falta otro que sí proponga", c.ExpectedChunks)
	}
	run := runMaterialCase(context.Background(), testDeps(model), c)

	if run.Outcome != outcomeComplete || len(run.Attempts) != 1 || run.Metrics.Cost.Redeliveries != 0 {
		t.Fatalf("desenlace %q con %d entregas (se espera completo, sin reentregas)", run.Outcome, len(run.Attempts))
	}
	propose := run.Metrics.Cost.Propose
	if propose.QualityRetries != 1 || propose.InvalidOutputs != 2 || propose.ProviderErrors != 0 || propose.Calls != 5*c.ExpectedChunks+1 {
		t.Fatalf("cuentas de «preguntar»: %+v con %d trozos", propose, c.ExpectedChunks)
	}
	// El trozo del bucle se queda con los otros dos tipos que proponen.
	first := run.Chunks[0]
	if first.Status != storeStatusDone || first.Proposed != 2 || len(first.ExhaustedTypes) != 1 || first.ExhaustedTypes[0] != "true_false" {
		t.Fatalf("el trozo del bucle: %+v", first)
	}
	if len(run.Candidates) != 3*c.ExpectedChunks-1 || run.Metrics.Propose.ExhaustedByType["true_false"] != 1 {
		t.Fatalf("hay %d candidatas y agotados %v", len(run.Candidates), run.Metrics.Propose.ExhaustedByType)
	}
	if run.Flow == nil || run.Flow.Outcome != "degraded" || run.Flow.ReasonCode != "no_true_false_quality" || run.Flow.Chunks[0].ReasonCode != "no_true_false_quality" {
		t.Fatalf("métricas de flujo inesperadas: %+v", run.Flow)
	}
	saveCaseRun(t, run)
}

func TestRail_ServiceParkResumesAndCompletes(t *testing.T) {
	c := prepareTestPDF(t, testRailLongPDF)
	if c.ExpectedChunks < 2 {
		t.Fatalf("el PDF de prueba da %d trozo: hace falta un segundo trozo", c.ExpectedChunks)
	}

	// Caso 1: el servicio cae en la segunda lectura y no vuelve -> aparca hasta maxResumes.
	model := workingModel()
	okDigest := model.digest
	calls := 0
	model.digest = func(in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		calls++
		if calls == 1 {
			return okDigest(in)
		}
		return nil, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
	}
	run := runMaterialCase(context.Background(), testDeps(model), c)

	if run.Outcome != outcomeIncomplete || len(run.Attempts) != 1+maxResumes {
		t.Fatalf("desenlace %q con %d entregas (se espera incomplete tras %d)", run.Outcome, len(run.Attempts), 1+maxResumes)
	}
	for i, a := range run.Attempts {
		if !a.Parked || a.WaitingOn != "service" || a.ReasonCode != "digest_chunk_service" {
			t.Fatalf("intento %d: %+v (se espera parked waiting_on=service reason_code=digest_chunk_service)", i, a)
		}
	}
	if run.Flow == nil || run.Flow.Parks != 1+maxResumes || run.Flow.Resumes != maxResumes || run.Flow.WaitingOn != "service" || run.Flow.ReasonCode != "digest_chunk_service" {
		t.Fatalf("flow metrics tras agotar reanudaciones: %+v", run.Flow)
	}
	if run.Chunks[0].Status != storeStatusDone || len(run.Candidates) != 3 || run.JobStatus != storeStatusProcessing {
		t.Fatalf("lo parcial: trozo 0 %s, %d candidatas, job %s", run.Chunks[0].Status, len(run.Candidates), run.JobStatus)
	}
	saveCaseRun(t, run)

	// Caso 2: el servicio cae en la 2da llamada de score_relevance, aparca y recupera al reanudar sin repetir fase 1 ni dedupe.
	recovered := workingModel()
	var digestCount, proposeCount, relCount atomic.Int32
	origDigest := recovered.digest
	origPropose := recovered.propose
	recovered.digest = func(in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
		digestCount.Add(1)
		return origDigest(in)
	}
	recovered.propose = func(in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		proposeCount.Add(1)
		return origPropose(in)
	}
	var failedOnce atomic.Bool
	recovered.relevance = func(llm.RelevanceRequest) (llm.RelevanceResult, error) {
		n := relCount.Add(1)
		if n == 2 && failedOnce.CompareAndSwap(false, true) {
			return llm.RelevanceResult{}, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
		}
		return llm.RelevanceResult{Score: 0.9}, nil
	}
	run = runMaterialCase(context.Background(), testDeps(recovered), c)

	if run.Outcome != outcomeComplete || len(run.Attempts) != 2 {
		t.Fatalf("tras volver el proveedor: %q con %d intentos (esperado complete en 2)", run.Outcome, len(run.Attempts))
	}
	if !run.Attempts[0].Parked || run.Attempts[0].WaitingOn != "service" || run.Attempts[0].ReasonCode != "score_relevance_service" {
		t.Fatalf("primer intento debía aparcar en score_relevance_service: %+v", run.Attempts[0])
	}
	if run.Attempts[1].Parked || run.Attempts[1].WaitingOn != "" || run.Attempts[1].ReasonCode != "" {
		t.Fatalf("segundo intento debía limpiar waiting_on y reason_code: %+v", run.Attempts[1])
	}
	if run.Flow == nil || run.Flow.Parks != 1 || run.Flow.Resumes != 1 || run.Flow.WaitingOn != "" || run.Flow.ReasonCode != "" || run.Flow.Outcome != "" {
		t.Fatalf("flow metrics tras reanudación exitosa: %+v", run.Flow)
	}
	if int(digestCount.Load()) != c.ExpectedChunks || int(proposeCount.Load()) != 5*c.ExpectedChunks {
		t.Fatalf("no debía repetir fase 1 al reanudar fase 2: digest=%d propose=%d", digestCount.Load(), proposeCount.Load())
	}
	saveCaseRun(t, run)
}

func TestRail_AssertionsOnJobAndChunkReasons(t *testing.T) {
	c := prepareTestPDF(t, testRailLongPDF)
	if c.ExpectedChunks < 2 {
		t.Fatalf("el PDF de prueba da %d trozo: hace falta >=2 trozos", c.ExpectedChunks)
	}

	model := workingModel()
	origPropose := model.propose
	var proposeMSCalls int
	model.propose = func(in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType == "multiple_select" {
			proposeMSCalls++
			if proposeMSCalls <= 2 { // chunk 0: llamada y reintento agotan por calidad
				return nil, fmt.Errorf("proponiendo: %w", ollama.ErrRepeatLimit)
			}
		}
		return origPropose(in)
	}
	var verifyCalls int
	model.verify = func(llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
		verifyCalls++
		switch verifyCalls {
		case 3: // primera candidata del chunk 1 -> unsupported
			return llm.VerifyUnsupported, nil
		case 4, 5: // segunda candidata del chunk 1 -> dos fallos de calidad -> unverified_quality
			return "", fmt.Errorf("%w: json roto", llm.ErrLLMQuality)
		default:
			return llm.VerifySupported, nil
		}
	}

	run := runMaterialCase(context.Background(), testDeps(model), c)

	if run.Outcome != outcomeComplete || run.JobStatus != storeStatusDone || run.JobPhase != 2 {
		t.Fatalf("desenlace inesperado: outcome=%s status=%s phase=%d", run.Outcome, run.JobStatus, run.JobPhase)
	}
	if run.Flow == nil {
		t.Fatal("run.Flow es nil")
	}
	if run.Flow.Outcome != "degraded" || run.Flow.ReasonCode != "no_multiple_select_quality" {
		t.Fatalf("job outcome/reason_code = %q / %q (esperado degraded / no_multiple_select_quality)", run.Flow.Outcome, run.Flow.ReasonCode)
	}
	if run.Flow.WaitingOn != "" || run.Flow.Resumes != 0 || run.Flow.Parks != 0 {
		t.Fatalf("no debía aparcar/reanudar: %+v", run.Flow)
	}
	if run.Flow.ChunksDegraded != 1 || run.Flow.ChunksFailed != 0 {
		t.Fatalf("chunks degraded/failed = %d/%d", run.Flow.ChunksDegraded, run.Flow.ChunksFailed)
	}
	if len(run.Flow.Chunks) < 2 || run.Flow.Chunks[0].ReasonCode != "no_multiple_select_quality" || run.Flow.Chunks[1].ReasonCode != "" {
		t.Fatalf("razones por trozo inesperadas: %+v", run.Flow.Chunks)
	}
	if run.Flow.CandidatesRejected != 1 || run.Flow.CandidatesUnverified != 1 || run.Flow.UnverifiedByReason["unverified_quality"] != 1 {
		t.Fatalf("conteos de verificación inesperados: %+v", run.Flow)
	}
	if run.Flow.TriesByCause["quality"] != 4 {
		t.Fatalf("tries_by_cause[quality] = %d, quiero 4 (2 propose + 2 verify)", run.Flow.TriesByCause["quality"])
	}
	saveCaseRun(t, run)
}

func TestRail_NoSelectedIsDataNotRedelivery(t *testing.T) {
	model := workingModel()
	model.relevance = func(llm.RelevanceRequest) (llm.RelevanceResult, error) {
		return llm.RelevanceResult{Score: 0}, nil // nada es relevante: todo cae
	}
	run := runMaterialCase(context.Background(), testDeps(model), prepareTestCase(t))

	// Sin seleccionadas la entrega falla como failed/2 con reason_code no_selected, sin reanudaciones.
	if run.Outcome != outcomeNoDraft || len(run.Attempts) != 1 {
		t.Fatalf("desenlace %q con entregas %+v (se espera sin borrador en 1 intento)", run.Outcome, run.Attempts)
	}
	if run.Metrics.Draft.Selected != 0 || run.Metrics.Reduction.DroppedIrrelevant != len(run.Candidates) {
		t.Fatalf("reducción: %+v", run.Metrics.Reduction)
	}
	if run.JobStatus != storeStatusFailed || run.JobPhase != 2 || run.JobLastError != "Ninguna pregunta generada pasó los filtros: no hay borrador." {
		t.Fatalf("job en %s fase %d con %q (se espera failed fase 2)", run.JobStatus, run.JobPhase, run.JobLastError)
	}
	if run.Flow == nil || run.Flow.ReasonCode != "no_selected" || run.Flow.WaitingOn != "" {
		t.Fatalf("flow metrics no_selected: %+v", run.Flow)
	}
	saveCaseRun(t, run)
}
