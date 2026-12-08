package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// HU-WORKER.5: «preguntar» por tipo, con el proveedor doble (ningún modelo).

var allTypes = []string{"multiple_choice", "multiple_select", "true_false", "short_answer", "open_ended"}

// oneOfEach responde a cada tipo con una candidata válida de ese tipo.
func oneOfEach() map[string][]proposeOutcome {
	cands := map[string]materialpipeline.CandidatePayloadV1{
		"multiple_choice": {Version: 1, QuestionType: "multiple_choice", QuestionText: "¿Qué gas se libera?", Options: []string{"Oxígeno", "Helio"}, CorrectAnswer: json.RawMessage(`"Oxígeno"`)},
		"multiple_select": {Version: 1, QuestionType: "multiple_select", QuestionText: "¿Qué necesita?", Options: []string{"Luz", "Agua", "Sal"}, CorrectAnswer: json.RawMessage(`["Luz","Agua"]`)},
		"true_false":      validCandidate(),
		"short_answer":    {Version: 1, QuestionType: "short_answer", QuestionText: "¿Qué pigmento absorbe la luz?", CorrectAnswer: json.RawMessage(`"clorofila"`)},
		"open_ended":      {Version: 1, QuestionType: "open_ended", QuestionText: "Explica la fotosíntesis.", Explanation: "Debe mencionar: luz"},
	}
	out := map[string][]proposeOutcome{}
	for qt, c := range cands {
		out[qt] = []proposeOutcome{{candidates: []materialpipeline.CandidatePayloadV1{c}}}
	}
	return out
}

var errTypeLoop = fmt.Errorf("%w: ollama cortó un bucle de repetición", llm.ErrLLMQuality)

func runOneChunk(t *testing.T, prov *mockMaterialProvider) *mockMaterialPipeline {
	t.Helper()
	pipe := &mockMaterialPipeline{job: processingJob(), pending: []*m2m.NextChunk{pendingChunk("c1")}}
	if err := newMaterialProcessor(onSettings(), pipe, prov).Process(context.Background(), materialEventJSON("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	return pipe
}

func savedTypes(t *testing.T, saved []m2m.CandidatePayload) []string {
	t.Helper()
	out := make([]string, len(saved))
	for i, c := range saved {
		var p materialpipeline.CandidatePayloadV1
		if err := json.Unmarshal(c.Payload, &p); err != nil {
			t.Fatal(err)
		}
		out[i] = p.QuestionType
	}
	return out
}

// Cinco llamadas por trozo, una por tipo y en su orden, cada una con su tipo, y nada más.
func TestProposeByType_FiveCallsInOrder(t *testing.T) {
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: oneOfEach()}
	pipe := runOneChunk(t, prov)

	if prov.proposeCalls != 5 || strings.Join(prov.proposeTypes, ",") != strings.Join(allTypes, ",") {
		t.Fatalf("calls %d with types %v", prov.proposeCalls, prov.proposeTypes)
	}
	for i, temp := range prov.proposeTemps {
		if temp != nil {
			t.Errorf("call %d forced temperature %v without a quality failure", i, *temp)
		}
	}
	if got := strings.Join(savedTypes(t, pipe.savedCandidates[0]), ","); got != strings.Join(allTypes, ",") {
		t.Fatalf("saved %s", got)
	}
}

// Un tipo en bucle gasta sus dos intentos (el segundo con jitter) y los otros cuatro siguen.
func TestProposeByType_OneTypeLoops_OthersGoOn(t *testing.T) {
	outcomes := oneOfEach()
	outcomes["true_false"] = []proposeOutcome{{err: errTypeLoop}}
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: outcomes}
	pipe := runOneChunk(t, prov)

	if prov.proposeCalls != 6 || prov.callsByType["true_false"] != 1+llmQualityRetries {
		t.Fatalf("calls %d, by type %v", prov.proposeCalls, prov.callsByType)
	}
	// La segunda llamada de verdadero o falso es la cuarta del trozo: va con jitter.
	if prov.proposeTypes[3] != "true_false" || prov.proposeTemps[3] == nil || *prov.proposeTemps[3] != llmRetryTemperature {
		t.Fatalf("the retry: types %v", prov.proposeTypes)
	}
	want := "multiple_choice,multiple_select,short_answer,open_ended"
	if got := strings.Join(savedTypes(t, pipe.savedCandidates[0]), ","); got != want {
		t.Fatalf("saved %s, want %s", got, want)
	}
	if len(pipe.markFailedChunks) != 0 {
		t.Fatalf("a type that loops does not isolate the chunk: %v", pipe.markFailedChunks)
	}
}

// El reintento de un tipo rescata su candidata.
func TestProposeByType_RetryRescuesTheType(t *testing.T) {
	outcomes := oneOfEach()
	outcomes["open_ended"] = append([]proposeOutcome{{err: errTypeLoop}}, outcomes["open_ended"]...)
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: outcomes}
	pipe := runOneChunk(t, prov)

	if prov.proposeCalls != 6 || len(pipe.savedCandidates[0]) != 5 {
		t.Fatalf("calls %d, saved %d", prov.proposeCalls, len(pipe.savedCandidates[0]))
	}
}

// Los cinco agotados dejan el trozo sin preguntas, como hoy: done, con su resumen, sin failed.
func TestProposeByType_AllFiveExhausted_ChunkWithoutQuestions(t *testing.T) {
	prov := &mockMaterialProvider{digest: validDigest(), proposeErr: errTypeLoop}
	pipe := runOneChunk(t, prov)

	if prov.proposeCalls != 5*(1+llmQualityRetries) {
		t.Fatalf("calls %d, want %d", prov.proposeCalls, 5*(1+llmQualityRetries))
	}
	if pipe.saveCalls != 1 || len(pipe.savedCandidates[0]) != 0 || pipe.savedSummaries[0] != validDigest().Summary {
		t.Fatalf("saved %d with %v", pipe.saveCalls, pipe.savedCandidates)
	}
	if len(pipe.markFailedChunks) != 0 {
		t.Fatalf("no failed chunk: %v", pipe.markFailedChunks)
	}
	assertPhase1EndNoDone(t, pipe)
}

// Una lista vacía es una respuesta: no se reintenta.
func TestProposeByType_EmptyListIsNotRetried(t *testing.T) {
	prov := &mockMaterialProvider{digest: validDigest(), candidates: []materialpipeline.CandidatePayloadV1{}}
	pipe := runOneChunk(t, prov)

	if prov.proposeCalls != 5 {
		t.Fatalf("calls %d, want 5", prov.proposeCalls)
	}
	if len(pipe.savedCandidates[0]) != 0 {
		t.Fatalf("saved %v", pipe.savedCandidates)
	}
}

// Un fallo de servicio sube como hoy: transitorio, sin reintento ni más tipos ni guardado.
func TestProposeByType_InfraErrorPropagates(t *testing.T) {
	outcomes := oneOfEach()
	outcomes["multiple_select"] = []proposeOutcome{{err: errors.New("ollama request failed: connection refused")}}
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: outcomes}
	pipe := &mockMaterialPipeline{job: processingJob(), pending: []*m2m.NextChunk{pendingChunk("c1")}}

	err := newMaterialProcessor(onSettings(), pipe, prov).Process(context.Background(), materialEventJSON("job-1", "mat-1", "school-1"))
	if err == nil || classifyError(err) != ErrorTypeTransient {
		t.Fatalf("an infra failure is transient, got %v", err)
	}
	if prov.proposeCalls != 2 || pipe.saveCalls != 0 || len(pipe.markFailedChunks) != 0 {
		t.Fatalf("calls %d, saved %d, failed %v", prov.proposeCalls, pipe.saveCalls, pipe.markFailedChunks)
	}
}

// El flujo: un PDF de tres trozos y un tipo que falla en el segundo. El job cierra y ese
// trozo aporta los otros cuatro tipos.
func TestProposeByType_ThreeChunks_OneTypeFailsInOne(t *testing.T) {
	outcomes := oneOfEach()
	// Por número de llamada del tipo: trozo 1 bien; trozo 2, la llamada y su reintento
	// fallan; trozo 3 bien.
	ok := outcomes["short_answer"][0]
	outcomes["short_answer"] = []proposeOutcome{ok, {err: errTypeLoop}, {err: errTypeLoop}, ok}
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: outcomes}
	second, third := pendingChunk("c2"), pendingChunk("c3")
	second.Seq, third.Seq = 1, 2
	pipe := &mockMaterialPipeline{job: processingJob(), pending: []*m2m.NextChunk{pendingChunk("c1"), second, third}}

	if err := newMaterialProcessor(onSettings(), pipe, prov).Process(context.Background(), materialEventJSON("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if pipe.saveCalls != 3 {
		t.Fatalf("saved %d chunks, want 3", pipe.saveCalls)
	}
	for i, want := range []int{5, 4, 5} {
		if got := len(pipe.savedCandidates[i]); got != want {
			t.Errorf("chunk %d saved %d candidates, want %d", i, got, want)
		}
	}
	if strings.Contains(strings.Join(savedTypes(t, pipe.savedCandidates[1]), ","), "short_answer") {
		t.Errorf("the second chunk has a short answer: %v", savedTypes(t, pipe.savedCandidates[1]))
	}
	if prov.proposeCalls != 3*5+1 || len(pipe.markFailedChunks) != 0 {
		t.Fatalf("calls %d, failed %v", prov.proposeCalls, pipe.markFailedChunks)
	}
	assertPhase1EndNoDone(t, pipe)
}
