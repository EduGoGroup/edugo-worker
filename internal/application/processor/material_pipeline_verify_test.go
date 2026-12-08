package processor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// HU-WORKER.5, D2: el verificador de candidatas, con el proveedor doble (ningún modelo).

var errVerifyInvalid = fmt.Errorf("%w: veredicto fuera de esquema", llm.ErrLLMQuality)

// Una llamada por candidata consolidada, en su orden, con las ideas del trozo y la
// candidata misma; todas supported se guardan todas.
func TestVerify_OneCallPerCandidate(t *testing.T) {
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: oneOfEach()}
	pipe := runOneChunk(t, prov)

	if prov.verifyCalls != 5 {
		t.Fatalf("verify calls %d, want 5", prov.verifyCalls)
	}
	art := validDigest().Artifacts
	wantIdeas := strings.Join(append(append([]string{}, art.MainIdeas...), art.SecondaryIdeas...), "|")
	for i, req := range prov.verifyRequests {
		if req.Candidate.QuestionType != allTypes[i] {
			t.Errorf("call %d judged %q, want %q", i, req.Candidate.QuestionType, allTypes[i])
		}
		if got := strings.Join(req.Ideas, "|"); got != wantIdeas {
			t.Errorf("call %d ideas %q, want %q", i, got, wantIdeas)
		}
		if req.Temperature != nil {
			t.Errorf("call %d forced temperature without a quality failure", i)
		}
	}
	if len(pipe.savedCandidates[0]) != 5 {
		t.Fatalf("saved %d, want 5", len(pipe.savedCandidates[0]))
	}
}

// La rechazada no se guarda; las demás sí, en su orden.
func TestVerify_UnsupportedIsNotSaved(t *testing.T) {
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: oneOfEach(), verifyOutcomes: []verifyOutcome{
		{verdict: llm.VerifySupported}, {verdict: llm.VerifySupported}, {verdict: llm.VerifyUnsupported},
	}}
	pipe := runOneChunk(t, prov)

	want := "multiple_choice,multiple_select,short_answer,open_ended"
	if got := strings.Join(savedTypes(t, pipe.savedCandidates[0]), ","); got != want {
		t.Fatalf("saved %s, want %s", got, want)
	}
	if len(pipe.markFailedChunks) != 0 {
		t.Fatalf("a rejection does not isolate the chunk: %v", pipe.markFailedChunks)
	}
}

// Todas rechazadas: el trozo se guarda sin candidatas, con su resumen, como hoy.
func TestVerify_AllRejected_ChunkWithoutQuestions(t *testing.T) {
	no := verifyOutcome{verdict: llm.VerifyUnsupported}
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: oneOfEach(), verifyOutcomes: []verifyOutcome{no, no, no, no, no}}
	pipe := runOneChunk(t, prov)

	if pipe.saveCalls != 1 || len(pipe.savedCandidates[0]) != 0 || pipe.savedSummaries[0] != validDigest().Summary {
		t.Fatalf("saved %d with %v", pipe.saveCalls, pipe.savedCandidates)
	}
	assertPhase1EndNoDone(t, pipe)
}

// Una salida inválida se reintenta una vez con jitter; el veredicto del reintento manda.
func TestVerify_RetryDecides(t *testing.T) {
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: oneOfEach(), verifyOutcomes: []verifyOutcome{
		{err: errVerifyInvalid}, {verdict: llm.VerifyUnsupported},
	}}
	pipe := runOneChunk(t, prov)

	if prov.verifyCalls != 6 {
		t.Fatalf("verify calls %d, want 6", prov.verifyCalls)
	}
	if retry := prov.verifyRequests[1]; retry.Temperature == nil || *retry.Temperature != llmRetryTemperature ||
		retry.Candidate.QuestionType != "multiple_choice" {
		t.Fatalf("the retry: %+v", retry)
	}
	if got := strings.Join(savedTypes(t, pipe.savedCandidates[0]), ","); strings.Contains(got, "multiple_choice,") {
		t.Fatalf("the rejected one was saved: %s", got)
	}
}

// Dos salidas inválidas: la candidata pasa sin verificar (no se pierde por el verificador).
func TestVerify_TwoInvalid_PassesUnverified(t *testing.T) {
	bad := verifyOutcome{err: errVerifyInvalid}
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: oneOfEach(), verifyOutcomes: []verifyOutcome{bad, bad}}
	pipe := runOneChunk(t, prov)

	if prov.verifyCalls != 1+llmQualityRetries+4 || len(pipe.savedCandidates[0]) != 5 {
		t.Fatalf("calls %d, saved %d", prov.verifyCalls, len(pipe.savedCandidates[0]))
	}
}

// Un fallo de servicio del verificador sube transitorio y el trozo no se guarda.
func TestVerify_InfraErrorPropagates(t *testing.T) {
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: oneOfEach(), verifyOutcomes: []verifyOutcome{
		{verdict: llm.VerifySupported}, {err: errors.New("ollama request failed: connection refused")},
	}}
	pipe := &mockMaterialPipeline{job: processingJob(), pending: []*m2m.NextChunk{pendingChunk("c1")}}

	err := newMaterialProcessor(onSettings(), pipe, prov).Process(context.Background(), materialEventJSON("job-1", "mat-1", "school-1"))
	if err == nil || classifyError(err) != ErrorTypeTransient {
		t.Fatalf("an infra failure is transient, got %v", err)
	}
	if prov.verifyCalls != 2 || pipe.saveCalls != 0 {
		t.Fatalf("verify calls %d, saved %d", prov.verifyCalls, pipe.saveCalls)
	}
}

// Sin candidatas no hay nada que verificar.
func TestVerify_NoCandidates_NoCalls(t *testing.T) {
	prov := &mockMaterialProvider{digest: validDigest(), proposeErr: errTypeLoop}
	runOneChunk(t, prov)

	if prov.verifyCalls != 0 {
		t.Fatalf("verify calls %d, want 0", prov.verifyCalls)
	}
}

// Lo que el consolidador descartó (fuera de contrato o de otro tipo) no llega al
// verificador: una llamada por candidata que pasó el contrato, ni una más.
func TestVerify_DiscardedNeverReachTheVerifier(t *testing.T) {
	outcomes := oneOfEach()
	broken := validCandidate()
	broken.CorrectAnswer = nil
	// «verdadero o falso» trae una rota y una de otro tipo además de la suya.
	other := outcomes["short_answer"][0].candidates[0]
	outcomes["true_false"] = []proposeOutcome{{candidates: append([]materialpipeline.CandidatePayloadV1{broken, other}, outcomes["true_false"][0].candidates...)}}
	prov := &mockMaterialProvider{digest: validDigest(), proposeByType: outcomes}
	pipe := runOneChunk(t, prov)

	if prov.verifyCalls != 5 || len(pipe.savedCandidates[0]) != 5 {
		t.Fatalf("verify calls %d, saved %d; want 5 and 5", prov.verifyCalls, len(pipe.savedCandidates[0]))
	}
	for i, req := range prov.verifyRequests {
		if req.Candidate.QuestionType != allTypes[i] {
			t.Errorf("call %d judged %q, want %q", i, req.Candidate.QuestionType, allTypes[i])
		}
	}
}
