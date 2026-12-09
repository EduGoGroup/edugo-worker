package main

import (
	"encoding/json"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

func TestAnswerInChunk_ByType(t *testing.T) {
	chunk := "El 7 de agosto de 1819 Bolívar venció en la batalla de Boyacá y entró en Bogotá."
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	cases := []struct {
		name string
		c    materialpipeline.CandidatePayloadV1
		want []string
	}{
		{"corta, toda (sin tildes ni mayúsculas)", materialpipeline.CandidatePayloadV1{QuestionType: "short_answer", CorrectAnswer: raw("la batalla de BOYACA")}, []string{supportFull}},
		{"corta, a medias", materialpipeline.CandidatePayloadV1{QuestionType: "short_answer", CorrectAnswer: raw("Boyacá y Carabobo")}, []string{supportPartial}},
		{"opción múltiple, no", materialpipeline.CandidatePayloadV1{QuestionType: "multiple_choice", CorrectAnswer: raw("San Martín cruzó los Andes")}, []string{supportNone}},
		{"selección múltiple, opción por opción", materialpipeline.CandidatePayloadV1{QuestionType: "multiple_select", CorrectAnswer: raw([]string{"Bogotá", "Lima"})}, []string{supportFull, supportNone}},
		{"verdadero o falso no aplica", materialpipeline.CandidatePayloadV1{QuestionType: "true_false", CorrectAnswer: raw("true")}, []string{supportNotApplicable}},
		{"abierta no aplica", materialpipeline.CandidatePayloadV1{QuestionType: "open_ended"}, []string{supportNotApplicable}},
		{"respuesta solo de palabras vacías", materialpipeline.CandidatePayloadV1{QuestionType: "short_answer", CorrectAnswer: raw("de la")}, []string{supportNotApplicable}},
	}
	for _, tc := range cases {
		got := answerInChunk(tc.c, chunk)
		if len(got) != len(tc.want) {
			t.Errorf("%s: %v, se espera %v", tc.name, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s: %v, se espera %v", tc.name, got, tc.want)
			}
		}
	}
}

func TestSectionCoverage_ChunkBelongsWhereItStarts(t *testing.T) {
	// El texto extraído trae ligaduras y saltos que el título declarado no tiene.
	text := "Documento de prueba 1. El ﬁnal  del\nsiglo uno dos tres 2. Las causas cuatro cinco seis siete 3. El cierre ocho nueve"
	titles := []string{"1. El final del siglo", "2. Las causas", "3. El cierre"}
	sections, err := sectionOffsets(text, titles)
	if err != nil {
		t.Fatalf("sectionOffsets: %v", err)
	}
	chunks := []string{
		"Documento de prueba 1. El ﬁnal del siglo uno", // empieza antes del primer título: cuenta en la sección 0
		"dos tres 2. Las causas cuatro",                // empieza en la sección 0 aunque contenga el título de la 1
		"cinco seis siete 3. El cierre",                // empieza en la sección 1
		"ocho nueve",                                   // empieza en la sección 2
	}
	offsets := chunkOffsets(text, chunks)
	want := []int{0, 0, 1, 2}
	for i, off := range offsets {
		if got := sectionOfOffset(off, sections); got != want[i] {
			t.Errorf("trozo %d: sección %d, se espera %d", i, got, want[i])
		}
	}
	if got := sectionOfOffset(10, nil); got != -1 {
		t.Errorf("sin secciones declaradas: %d, se espera -1", got)
	}
	if _, err := sectionOffsets(text, []string{"1. El final del siglo", "9. No existe"}); err == nil {
		t.Error("un título que no aparece debe dar error")
	}
	if _, err := sectionOffsets(text, []string{"2. Las causas", "1. El final del siglo"}); err == nil {
		t.Error("los títulos fuera de orden deben dar error")
	}
}

func TestCandidatesPerChunkDistribution(t *testing.T) {
	d := newDistribution([]int{4, 2, 4, 3})
	if d.Min != 2 || d.Max != 4 || d.Median != 3.5 {
		t.Fatalf("mín/mediana/máx: %d/%v/%d, se espera 2/3.5/4", d.Min, d.Median, d.Max)
	}
	if d.Histogram[4] != 2 || d.Histogram[2] != 1 || d.Histogram[3] != 1 || len(d.Histogram) != 3 {
		t.Fatalf("reparto: %v", d.Histogram)
	}
	if got := histogramString(d.Histogram); got != "2×1 3×1 4×2" {
		t.Fatalf("reparto escrito: %q", got)
	}
	if odd := newDistribution([]int{5, 1, 3}); odd.Median != 3 {
		t.Fatalf("mediana impar: %v", odd.Median)
	}
	if empty := newDistribution(nil); empty.Min != 0 || empty.Max != 0 || len(empty.Histogram) != 0 {
		t.Fatalf("reparto vacío: %+v", empty)
	}
}

func TestSourceIdeasSubset(t *testing.T) {
	given := []string{"La batalla de Boyacá fue en 1819.", "Bolívar cruzó los Andes"}
	total, ok := sourceIdeasGiven([]string{"la batalla de boyaca fue en 1819", "Una idea que el modelo inventó"}, given)
	if total != 2 || ok != 1 {
		t.Fatalf("dadas %d de %d, se espera 1 de 2", ok, total)
	}
	if total, ok := sourceIdeasGiven(nil, given); total != 0 || ok != 0 {
		t.Fatalf("sin source_ideas: %d de %d", ok, total)
	}
}

// HU-WORKER.5: las llamadas finales de «preguntar» de un trozo, una por tipo, se cuentan
// juntas; un tipo agotado queda dicho, y el trozo sin ninguna candidata también.
func TestApplyProposals_CountsByType(t *testing.T) {
	newMetrics := func() *caseMetrics {
		var m caseMetrics
		m.Generation.ProposedTypes = map[string]int{}
		m.Generation.DiscardedByContract = []discardedRun{}
		m.Propose.ExhaustedByType = map[string]int{}
		return &m
	}
	m := newMetrics()
	cr := chunkRun{Seq: 4, ProposedTypes: map[string]int{}}
	applyProposals(m, &cr, []proposal{
		{QuestionType: "multiple_choice", Candidates: []proposedCandidate{{Type: "multiple_choice", Valid: true}}},
		{QuestionType: "true_false", ErrorKind: errKindInvalidOutput},
		{QuestionType: "short_answer", Candidates: []proposedCandidate{{Type: "true_false", Valid: true}, {Type: "short_answer", Valid: false, Issues: []string{"x"}}}},
		{QuestionType: "open_ended", Candidates: []proposedCandidate{}},
	})
	if cr.Proposed != 3 || len(cr.ExhaustedTypes) != 1 || cr.ExhaustedTypes[0] != "true_false" {
		t.Fatalf("chunk: %+v", cr)
	}
	if m.Propose.ExhaustedByType["true_false"] != 1 || m.Propose.ChunksWithoutProposed != 0 {
		t.Fatalf("propose: %+v", m.Propose)
	}
	// Una fuera de contrato y una de otro tipo: dos descartes, con su motivo.
	if d := m.Generation.DiscardedByContract; len(d) != 2 || d[0].ChunkSeq != 4 || d[0].Issues[0] != "tipo distinto del pedido: short_answer" || d[1].Issues[0] != "x" {
		t.Fatalf("discarded: %+v", d)
	}

	empty := newMetrics()
	cr2 := chunkRun{Seq: 5, ProposedTypes: map[string]int{}}
	applyProposals(empty, &cr2, []proposal{{QuestionType: "open_ended", ErrorKind: errKindInvalidOutput}, {QuestionType: "true_false"}})
	if empty.Propose.ChunksWithoutProposed != 1 || cr2.Proposed != 0 {
		t.Fatalf("a chunk without candidates: %+v", empty.Propose)
	}
}

// The verifier counts by type, from the last call of each candidate, and keeps the
// rejected ones whole (HU-WORKER.5, D2).
func TestApplyVerdicts_CountsByTypeAndKeepsRejected(t *testing.T) {
	var m caseMetrics
	m.Propose.Verify = map[string]*verifyCounts{}
	m.Propose.Rejected = []rejectedRun{}
	a, b := json.RawMessage(`{"q":"a"}`), json.RawMessage(`{"q":"b"}`)
	applyVerdicts(&m, []verification{
		{ChunkText: "t1", QuestionType: "true_false", Payload: a, Verdict: "supported"},
		{ChunkText: "t1", QuestionType: "short_answer", Payload: b, ErrorKind: errKindInvalidOutput},
		{ChunkText: "t1", QuestionType: "short_answer", Payload: b, Retry: true, Verdict: "unsupported"},
		{ChunkText: "t2", QuestionType: "true_false", Payload: a, ErrorKind: errKindInvalidOutput},
		{ChunkText: "t2", QuestionType: "true_false", Payload: a, Retry: true, ErrorKind: errKindInvalidOutput},
	}, map[string]int{"t1": 0, "t2": 3}, map[int]int{0: 1, 3: 2})

	if tf := m.Propose.Verify["true_false"]; tf == nil || tf.Verified != 1 || tf.Unverified != 1 || tf.Rejected != 0 {
		t.Fatalf("true_false: %+v", tf)
	}
	if sa := m.Propose.Verify["short_answer"]; sa == nil || sa.Rejected != 1 || sa.Verified != 0 || sa.Unverified != 0 {
		t.Fatalf("short_answer: %+v", sa)
	}
	if r := m.Propose.Rejected; len(r) != 1 || r[0].ChunkSeq != 0 || r[0].Section != 1 || string(r[0].Payload) != `{"q":"b"}` {
		t.Fatalf("rejected: %+v", r)
	}
}

func TestComputeCaseMetrics_IncludesFlowJobAndChunkReasons(t *testing.T) {
	store := newMemoryStore("job-flow-metrics", "")
	store.job.Status = storeStatusDone
	store.job.Phase = 2
	outcome := m2m.JobOutcomeDegraded
	jobReason := "no_multiple_select_quality"
	store.job.Outcome = &outcome
	store.job.ReasonCode = &jobReason
	store.job.ResumeCount = 1
	store.parks = 1

	chunkReason0 := "no_multiple_select_quality"
	chunkReason1 := "digest_exhausted_quality"
	store.chunks = []*memChunk{
		{id: "chunk-000", seq: 0, text: "texto cero", status: storeStatusDone, reasonCode: &chunkReason0},
		{id: "chunk-001", seq: 1, text: "texto uno", status: storeStatusFailed, failReason: "aislado", reasonCode: &chunkReason1},
	}
	store.insertCandidate(store.chunks[0], json.RawMessage(`{"version":1,"question_type":"short_answer","question_text":"q1","correct_answer":"a"}`), candStatusCandidate, nil)
	rej := string(material.ReasonVerifierUnsupported)
	store.insertCandidate(store.chunks[0], json.RawMessage(`{"version":1,"question_type":"short_answer","question_text":"q2","correct_answer":"b"}`), candStatusDroppedIrrelevant, &rej)
	unv := "unverified_quality"
	store.insertCandidate(store.chunks[0], json.RawMessage(`{"version":1,"question_type":"short_answer","question_text":"q3","correct_answer":"c"}`), candStatusCandidate, &unv)

	res := &railResult{
		store:     store,
		model:     newProbeModel(&fakeModel{}),
		embedder:  &probeEmbedder{},
		dedupe:    &dedupeProbe{},
		relevance: &relevanceProbe{},
		quality:   &qualityProbe{},
		selection: &selectionProbe{},
		tries: []flow.TryEvent{
			{Flow: material.Kind, Step: material.StepProposeMultipleSelect, Try: 1, Outcome: flow.Retryable, Cause: flow.CauseQuality},
			{Flow: material.Kind, Step: material.StepScoreRelevance, Try: 1, Outcome: flow.Retryable, Cause: flow.CauseService},
		},
	}

	m, _ := computeCaseMetrics(res, "texto cero texto uno", nil, 10)
	if m.Flow == nil {
		t.Fatal("m.Flow es nil")
	}
	if m.Flow.Outcome != "degraded" || m.Flow.ReasonCode != "no_multiple_select_quality" || m.Flow.WaitingOn != "" {
		t.Fatalf("job flow fields: %+v", m.Flow)
	}
	if m.Flow.Parks != 1 || m.Flow.Resumes != 1 {
		t.Fatalf("parks/resumes = %d/%d", m.Flow.Parks, m.Flow.Resumes)
	}
	if m.Flow.ChunksDegraded != 1 || m.Flow.ChunksFailed != 1 || len(m.Flow.Chunks) != 2 {
		t.Fatalf("chunk counts: %+v", m.Flow)
	}
	if m.Flow.Chunks[0].ReasonCode != "no_multiple_select_quality" || m.Flow.Chunks[1].ReasonCode != "digest_exhausted_quality" {
		t.Fatalf("chunk reasons: %+v", m.Flow.Chunks)
	}
	if m.Flow.CandidatesVerified != 1 || m.Flow.CandidatesRejected != 1 || m.Flow.CandidatesUnverified != 1 || m.Flow.UnverifiedByReason["unverified_quality"] != 1 {
		t.Fatalf("verify flow counts: %+v", m.Flow)
	}
	if m.Flow.TriesByCause["quality"] != 1 || m.Flow.TriesByCause["service"] != 1 || m.Flow.TriesByStep["score_relevance"] != 1 {
		t.Fatalf("observer counts: %+v", m.Flow)
	}
}
