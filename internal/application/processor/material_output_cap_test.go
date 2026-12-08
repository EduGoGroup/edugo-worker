package processor

import (
	"testing"
)

// HU-MINT.1: el procesador real con el proveedor Ollama real frente a un servidor de
// mentira que corta por longitud (done_reason: "length"). Ningún modelo es llamado.

func assertSameNumPredict(t *testing.T, calls []fakeOllamaCall, want float64) {
	t.Helper()
	for i, c := range calls {
		if c.options["num_predict"] != want {
			t.Errorf("llamada %d (%s): num_predict = %v, se esperaba %v", i, c.kind, c.options["num_predict"], want)
		}
	}
}

func TestMaterialProcess_ProposeLengthCut_RetriesThenEmptyAndContinues(t *testing.T) {
	fake, pipe := runMaterialCase(t, nil, map[string]map[int]bool{callPropose: {1: true, 2: true}})

	propose := fake.ofKind(callPropose)
	if len(propose) != 3 {
		t.Fatalf("se esperaban 3 llamadas a «preguntar» verdadero o falso (2 del primer trozo y 1 del segundo), hubo %d", len(propose))
	}
	assertRetryOptions(t, propose)
	assertSameNumPredict(t, propose, 1024)
	if pipe.saveCalls != 2 || len(pipe.savedCandidates[0]) != 0 || len(pipe.savedCandidates[1]) != 1 {
		t.Fatalf("el primer trozo se guarda sin candidatas y el segundo con la suya: %v", pipe.savedCandidates)
	}
	if len(pipe.markFailedChunks) != 0 {
		t.Fatalf("un corte por longitud en «preguntar» no aísla el trozo: %v", pipe.markFailedChunks)
	}
}

func TestMaterialProcess_DigestLengthCut_IsolatesChunk(t *testing.T) {
	fake, pipe := runMaterialCase(t, nil, map[string]map[int]bool{callSummary: {1: true, 2: true}})

	summary := fake.ofKind(callSummary)
	assertRetryOptions(t, summary)
	assertSameNumPredict(t, summary, 512)
	if len(pipe.markFailedChunks) != 1 || pipe.markFailedChunks[0] != "c1" {
		t.Fatalf("el trozo cortado debía quedar aislado: %v", pipe.markFailedChunks)
	}
	if pipe.saveCalls != 1 || len(pipe.savedCandidates[0]) != 1 || len(fake.ofKind(callPropose)) != 1 {
		t.Fatalf("el segundo trozo debía procesarse entero: guardados %d, candidatas %v", pipe.saveCalls, pipe.savedCandidates)
	}
}

func TestMaterialProcess_RepeatLoopThenLengthCut_NoThirdCall(t *testing.T) {
	fake, pipe := runMaterialCase(t,
		map[string]map[int]bool{callPropose: {1: true}},
		map[string]map[int]bool{callPropose: {2: true}},
	)

	propose := fake.ofKind(callPropose)
	if len(propose) != 3 {
		t.Fatalf("se esperaban 3 llamadas a «preguntar» verdadero o falso (2 del primer trozo, sin tercer intento, y 1 del segundo), hubo %d", len(propose))
	}
	assertRetryOptions(t, propose)
	assertSameNumPredict(t, propose, 1024)
	if pipe.saveCalls != 2 || len(pipe.savedCandidates[0]) != 0 || len(pipe.savedCandidates[1]) != 1 {
		t.Fatalf("el primer trozo se guarda sin candidatas y el segundo con la suya: %v", pipe.savedCandidates)
	}
	if len(pipe.markFailedChunks) != 0 {
		t.Fatalf("no debe aislar el trozo tras agotar reintentos en «preguntar»: %v", pipe.markFailedChunks)
	}
}
