package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

func strPtr(s string) *string { return &s }

func newChunkedStore(t *testing.T, n int) *memoryStore {
	t.Helper()
	s := newMemoryStore("job-1", "")
	chunks := make([]m2m.ChunkInput, n)
	for i := range chunks {
		chunks[i] = m2m.ChunkInput{Seq: i, ChunkText: "texto del trozo"}
	}
	if err := s.SaveChunks(context.Background(), "job-1", chunks); err != nil {
		t.Fatalf("SaveChunks: %v", err)
	}
	return s
}

func TestMemoryStore_NextPendingChunkChainsPrevSummary(t *testing.T) {
	ctx := context.Background()
	s := newChunkedStore(t, 3)

	first, err := s.GetNextPendingChunk(ctx, "job-1")
	if err != nil || first == nil || first.Seq != 0 || first.PrevSummary != nil {
		t.Fatalf("primer trozo: %+v, %v (se espera seq 0 sin resumen previo)", first, err)
	}
	if err := s.SaveChunkArtifacts(ctx, first.ChunkID, strPtr("resumen del 0"), json.RawMessage(`{}`), nil, nil); err != nil {
		t.Fatalf("SaveChunkArtifacts: %v", err)
	}
	second, _ := s.GetNextPendingChunk(ctx, "job-1")
	if second == nil || second.Seq != 1 || second.PrevSummary == nil || *second.PrevSummary != "resumen del 0" {
		t.Fatalf("segundo trozo: %+v (se espera el resumen del 0)", second)
	}
	// Un trozo aislado no deja resumen: el siguiente hereda el del más cercano que lo tenga.
	if err := s.MarkChunkFailed(ctx, second.ChunkID, "sin calidad", strPtr("digest_exhausted_quality")); err != nil {
		t.Fatalf("MarkChunkFailed: %v", err)
	}
	third, _ := s.GetNextPendingChunk(ctx, "job-1")
	if third == nil || third.Seq != 2 || third.PrevSummary == nil || *third.PrevSummary != "resumen del 0" {
		t.Fatalf("tercer trozo: %+v (se espera el resumen del 0, saltando el fallido)", third)
	}
	if err := s.SaveChunkArtifacts(ctx, third.ChunkID, strPtr("r2"), json.RawMessage(`{}`), nil, nil); err != nil {
		t.Fatalf("SaveChunkArtifacts: %v", err)
	}
	if next, _ := s.GetNextPendingChunk(ctx, "job-1"); next != nil {
		t.Fatalf("no deberían quedar pendientes: %+v", next)
	}
	job, _ := s.GetJob(ctx, "job-1")
	if job.ChunkCounts["done"] != 2 || job.ChunkCounts["failed"] != 1 {
		t.Fatalf("conteos de trozos: %v", job.ChunkCounts)
	}
	// Un trozo cerrado no se vuelve a cerrar ni se reemplaza el porcionado.
	if err := s.SaveChunkArtifacts(ctx, third.ChunkID, nil, nil, nil, nil); !errors.Is(err, m2m.ErrPipelineConflict) {
		t.Fatalf("cerrar dos veces: %v (se espera conflicto)", err)
	}
	if err := s.SaveChunks(ctx, "job-1", nil); !errors.Is(err, m2m.ErrPipelineConflict) {
		t.Fatalf("reporcionar con trozos cerrados: %v (se espera conflicto)", err)
	}
}

func TestMemoryStore_ListCandidatesOrder(t *testing.T) {
	ctx := context.Background()
	s := newChunkedStore(t, 2)
	// Se cierra antes el trozo 1 que el 0: el orden de la lista no es el de inserción.
	payload := []m2m.CandidatePayload{{Payload: json.RawMessage(`{"n":1}`)}, {Payload: json.RawMessage(`{"n":2}`)}}
	if err := s.SaveChunkArtifacts(ctx, "chunk-001", strPtr("r"), json.RawMessage(`{}`), nil, payload); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveChunkArtifacts(ctx, "chunk-000", strPtr("r"), json.RawMessage(`{}`), nil, payload); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListCandidates(ctx, "job-1")
	if err != nil || len(got) != 4 {
		t.Fatalf("ListCandidates: %d, %v", len(got), err)
	}
	for i := 1; i < len(got); i++ {
		a, b := got[i-1], got[i]
		if a.ChunkSequence > b.ChunkSequence || (a.ChunkSequence == b.ChunkSequence && a.ID >= b.ID) {
			t.Fatalf("orden roto en %d: %s(trozo %d) antes de %s(trozo %d)", i, a.ID, a.ChunkSequence, b.ID, b.ChunkSequence)
		}
	}
	if got[0].ChunkSequence != 0 || got[0].Status != candStatusCandidate {
		t.Fatalf("primera candidata: %+v", got[0])
	}
}

func TestMemoryStore_TerminalStatusConflict(t *testing.T) {
	ctx := context.Background()
	s := newMemoryStore("job-1", "")
	s.seedCandidates(json.RawMessage(`{}`), json.RawMessage(`{}`))
	dropped, selected := candStatusDroppedDup, candStatusSelected
	score := 0.7

	if _, err := s.UpdateCandidates(ctx, []m2m.CandidateUpdate{{ID: "cand-0001", Status: &dropped}}); err != nil {
		t.Fatalf("a terminal: %v", err)
	}
	// El mismo estado es idempotente; otro distinto es un conflicto y no escribe NADA del lote.
	if _, err := s.UpdateCandidates(ctx, []m2m.CandidateUpdate{{ID: "cand-0001", Status: &dropped}}); err != nil {
		t.Fatalf("mismo estado terminal: %v", err)
	}
	_, err := s.UpdateCandidates(ctx, []m2m.CandidateUpdate{
		{ID: "cand-0002", Score: &score},
		{ID: "cand-0001", Status: &selected},
	})
	if !errors.Is(err, m2m.ErrPipelineConflict) {
		t.Fatalf("terminal a otro estado: %v (se espera conflicto)", err)
	}
	got, _ := s.ListCandidates(ctx, "job-1")
	if got[0].Status != candStatusDroppedDup || got[1].Score != nil {
		t.Fatalf("el lote en conflicto escribió algo: %+v", got)
	}
	if _, err := s.UpdateCandidates(ctx, []m2m.CandidateUpdate{{ID: "no-existe", Score: &score}}); !errors.Is(err, m2m.ErrLearningPermanent) {
		t.Fatalf("candidata inexistente: %v (se espera permanente)", err)
	}

	// El job (HU-IA.5, la copia de learning): a processing o a failed desde pending o
	// processing; done NO es destino del PATCH; un terminal no cambia.
	off := newMemoryStore("job-2", "")
	if err := off.UpdateJobStatus(ctx, "job-2", storeStatusFailed, 0, strPtr("apagado")); err != nil {
		t.Fatalf("pending a failed (pipeline apagado): %v", err)
	}
	if err := off.UpdateJobStatus(ctx, "job-2", storeStatusProcessing, 0, nil); !errors.Is(err, m2m.ErrPipelineConflict) {
		t.Fatalf("failed a processing: %v (se espera conflicto)", err)
	}
	j := newMemoryStore("job-3", "")
	if err := j.UpdateJobStatus(ctx, "job-3", storeStatusDone, 1, nil); !errors.Is(err, m2m.ErrPipelineConflict) {
		t.Fatalf("pending a done: %v (se espera conflicto)", err)
	}
	_ = j.UpdateJobStatus(ctx, "job-3", storeStatusProcessing, 0, nil)
	if err := j.UpdateJobStatus(ctx, "job-3", storeStatusDone, 1, nil); !errors.Is(err, m2m.ErrPipelineConflict) {
		t.Fatalf("processing a done: %v (se espera conflicto: solo la entrega escribe done)", err)
	}
	// La fase no retrocede y el ancla de la fase 1 se fija una sola vez.
	if err := j.UpdateJobStatus(ctx, "job-3", storeStatusProcessing, 1, nil); err != nil || j.phase1Done.IsZero() {
		t.Fatalf("fin de la fase 1: %v, ancla %v", err, j.phase1Done)
	}
	anchor := j.phase1Done
	if err := j.UpdateJobStatus(ctx, "job-3", storeStatusProcessing, 0, nil); err != nil || j.job.Phase != 1 || !j.phase1Done.Equal(anchor) {
		t.Fatalf("un latido (processing/0): %v, fase %d, ancla movida=%v", err, j.job.Phase, !j.phase1Done.Equal(anchor))
	}
	// Sin seleccionadas, la entrega es el permanente tipado y el job no gana borrador.
	if _, _, err := j.DeliverJob(ctx, "job-3", nil, nil); !errors.Is(err, m2m.ErrNoSelectedCandidates) || !errors.Is(err, m2m.ErrLearningPermanent) || j.delivered() {
		t.Fatalf("entrega sin seleccionadas: %v, delivered=%v", err, j.delivered())
	}

	// La entrega cierra done/2 solo desde processing/1; reentregar devuelve el mismo
	// borrador y el done ya no cambia.
	k := newMemoryStore("job-4", "")
	k.seedCandidates(json.RawMessage(`{}`))
	if _, err := k.UpdateCandidates(ctx, []m2m.CandidateUpdate{{ID: "cand-0001", Status: &selected}}); err != nil {
		t.Fatalf("seleccionar: %v", err)
	}
	for _, from := range []string{storeStatusPending, storeStatusFailed} {
		k.job.Status = from
		if _, _, err := k.DeliverJob(ctx, "job-4", nil, nil); !errors.Is(err, m2m.ErrPipelineConflict) || k.delivered() {
			t.Fatalf("entrega desde %s: %v (se espera conflicto)", from, err)
		}
	}
	k.job.Status = storeStatusProcessing
	for _, badPhase := range []int16{0, 2} {
		k.job.Phase = badPhase
		if _, _, err := k.DeliverJob(ctx, "job-4", nil, nil); !errors.Is(err, m2m.ErrPipelineConflict) || k.delivered() {
			t.Fatalf("entrega desde processing/%d: %v (se espera conflicto)", badPhase, err)
		}
	}
	k.job.Phase = 1
	id, n, err := k.DeliverJob(ctx, "job-4", nil, nil)
	if err != nil || n != 1 || k.job.Status != storeStatusDone || k.job.Phase != 2 || !k.delivered() {
		t.Fatalf("entrega desde processing/1: %v, %d preguntas, job %s/%d", err, n, k.job.Status, k.job.Phase)
	}
	if again, _, err := k.DeliverJob(ctx, "job-4", nil, nil); err != nil || again != id {
		t.Fatalf("reentrega: %q, %v (se espera el mismo borrador %q)", again, err, id)
	}
	if err := k.UpdateJobStatus(ctx, "job-4", storeStatusFailed, 2, nil); !errors.Is(err, m2m.ErrPipelineConflict) {
		t.Fatalf("done a failed: %v (se espera conflicto)", err)
	}
}

func TestMemoryStore_JobIdeasUnion(t *testing.T) {
	ctx := context.Background()
	s := newChunkedStore(t, 3)
	art := func(ideas ...string) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{"version": 1, "main_ideas": ideas, "chunk_topic": "t"})
		return raw
	}
	_ = s.SaveChunkArtifacts(ctx, "chunk-000", strPtr("r"), art("idea A", "idea B"), nil, nil)
	_ = s.SaveChunkArtifacts(ctx, "chunk-001", strPtr("r"), art("idea B", "idea C"), nil, nil)
	// El tercer trozo queda pendiente: sus ideas no cuentan.
	got, err := s.GetJobIdeas(ctx, "job-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"idea A", "idea B", "idea C"}
	if len(got) != len(want) {
		t.Fatalf("ideas del job: %v, se espera %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ideas del job: %v, se espera %v", got, want)
		}
	}
}

func TestMemoryStore_CandidateReasonsAndValidation(t *testing.T) {
	ctx := context.Background()
	s := newChunkedStore(t, 2)

	// dropped_irrelevant without reason_code and invalid status must fail as permanent without mutating the chunk.
	if err := s.SaveChunkArtifacts(ctx, "chunk-000", strPtr("r"), json.RawMessage(`{}`), nil, []m2m.CandidatePayload{
		{Payload: json.RawMessage(`{"n":1}`), Status: candStatusDroppedIrrelevant},
	}); !errors.Is(err, m2m.ErrLearningPermanent) {
		t.Fatalf("dropped_irrelevant sin reason_code: %v (se espera ErrLearningPermanent)", err)
	}
	if err := s.SaveChunkArtifacts(ctx, "chunk-000", strPtr("r"), json.RawMessage(`{}`), nil, []m2m.CandidatePayload{
		{Payload: json.RawMessage(`{"n":1}`), Status: "inventado"},
	}); !errors.Is(err, m2m.ErrLearningPermanent) {
		t.Fatalf("status inválido: %v (se espera ErrLearningPermanent)", err)
	}
	if s.chunks[0].status != storeStatusPending || len(s.candidates) != 0 {
		t.Fatalf("error de validación no debe mutar trozo ni candidatas: status=%s cands=%d", s.chunks[0].status, len(s.candidates))
	}

	// Save a degraded chunk with verified, rejected, and unverified candidates.
	err := s.SaveChunkArtifacts(ctx, "chunk-000", strPtr("r"), json.RawMessage(`{}`), strPtr("no_multiple_select_quality"), []m2m.CandidatePayload{
		{Payload: json.RawMessage(`{"n":1}`)},
		{Payload: json.RawMessage(`{"n":2}`), Status: candStatusDroppedIrrelevant, ReasonCode: strPtr("verifier_unsupported")},
		{Payload: json.RawMessage(`{"n":3}`), ReasonCode: strPtr("unverified_quality")},
	})
	if err != nil {
		t.Fatalf("SaveChunkArtifacts válido: %v", err)
	}
	if s.chunks[0].reasonCode == nil || *s.chunks[0].reasonCode != "no_multiple_select_quality" {
		t.Fatalf("chunk reasonCode = %v", s.chunks[0].reasonCode)
	}
	cands, _ := s.ListCandidates(ctx, "job-1")
	if len(cands) != 3 {
		t.Fatalf("candidatas = %d, quiero 3", len(cands))
	}
	if cands[0].Status != candStatusCandidate || s.candidateReason(cands[0].ID) != "" {
		t.Fatalf("cand 0: %+v reason=%q", cands[0], s.candidateReason(cands[0].ID))
	}
	if cands[1].Status != candStatusDroppedIrrelevant || s.candidateReason(cands[1].ID) != "verifier_unsupported" {
		t.Fatalf("cand 1: %+v reason=%q", cands[1], s.candidateReason(cands[1].ID))
	}
	if cands[2].Status != candStatusCandidate || s.candidateReason(cands[2].ID) != "unverified_quality" {
		t.Fatalf("cand 2: %+v reason=%q", cands[2], s.candidateReason(cands[2].ID))
	}
}

func TestMemoryStore_ParkResumeFailAndDeliverReasons(t *testing.T) {
	ctx := context.Background()
	s := newMemoryStore("job-park", "")
	s.seedCandidates(json.RawMessage(`{}`))

	if err := s.ParkJob(ctx, "job-park", 1, "score_relevance_service"); err != nil {
		t.Fatalf("ParkJob: %v", err)
	}
	if !s.parked() {
		t.Fatal("el job debería quedar aparcado")
	}
	job, _ := s.GetJob(ctx, "job-park")
	if job.Status != storeStatusProcessing || job.Phase != 1 || job.WaitingOn == nil || *job.WaitingOn != m2m.WaitingOnService || job.ReasonCode == nil || *job.ReasonCode != "score_relevance_service" {
		t.Fatalf("job tras ParkJob: %+v", job)
	}

	s.resumeForSweep()
	job, _ = s.GetJob(ctx, "job-park")
	if job.ResumeCount != 1 || job.WaitingOn == nil || *job.WaitingOn != m2m.WaitingOnService {
		t.Fatalf("job tras resumeForSweep: %+v", job)
	}

	// UpdateJobStatus("processing", ..., nil) clears waiting_on while preserving prior reason_code.
	if err := s.UpdateJobStatus(ctx, "job-park", storeStatusProcessing, 1, nil); err != nil {
		t.Fatalf("UpdateJobStatus processing: %v", err)
	}
	job, _ = s.GetJob(ctx, "job-park")
	if job.WaitingOn != nil || job.ReasonCode == nil || *job.ReasonCode != "score_relevance_service" {
		t.Fatalf("UpdateJobStatus debe limpiar waiting_on y preservar reason_code: %+v", job)
	}

	// DeliverJob with nil outcome/reasonCode clears the prior park reason_code.
	sel := candStatusSelected
	if _, err := s.UpdateCandidates(ctx, []m2m.CandidateUpdate{{ID: "cand-0001", Status: &sel}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DeliverJob(ctx, "job-park", nil, nil); err != nil {
		t.Fatalf("DeliverJob: %v", err)
	}
	job, _ = s.GetJob(ctx, "job-park")
	if job.Status != storeStatusDone || job.ReasonCode != nil || job.Outcome != nil || job.WaitingOn != nil {
		t.Fatalf("DeliverJob limpio debía limpiar reason_code/waiting_on: %+v", job)
	}

	// Degraded DeliverJob preserves outcome and reason_code.
	sDeg := newMemoryStore("job-deg", "")
	sDeg.seedCandidates(json.RawMessage(`{}`))
	_, _ = sDeg.UpdateCandidates(ctx, []m2m.CandidateUpdate{{ID: "cand-0001", Status: &sel}})
	if _, _, err := sDeg.DeliverJob(ctx, "job-deg", strPtr(m2m.JobOutcomeDegraded), strPtr("no_multiple_select_quality")); err != nil {
		t.Fatalf("DeliverJob degradado: %v", err)
	}
	jobDeg, _ := sDeg.GetJob(ctx, "job-deg")
	if jobDeg.Outcome == nil || *jobDeg.Outcome != m2m.JobOutcomeDegraded || jobDeg.ReasonCode == nil || *jobDeg.ReasonCode != "no_multiple_select_quality" {
		t.Fatalf("job degradado: %+v", jobDeg)
	}

	// FailJob closes as failed, clears waiting_on, and rejects further transitions.
	sFail := newMemoryStore("job-fail", "")
	_ = sFail.ParkJob(ctx, "job-fail", 1, "digest_chunk_service")
	if err := sFail.FailJob(ctx, "job-fail", 1, "fallo definitivo", strPtr("no_selected")); err != nil {
		t.Fatalf("FailJob: %v", err)
	}
	jobFail, _ := sFail.GetJob(ctx, "job-fail")
	if !sFail.failed() || jobFail.WaitingOn != nil || jobFail.LastError == nil || *jobFail.LastError != "fallo definitivo" || jobFail.ReasonCode == nil || *jobFail.ReasonCode != "no_selected" {
		t.Fatalf("job failed: %+v", jobFail)
	}
	if err := sFail.ParkJob(ctx, "job-fail", 1, "otro"); !errors.Is(err, m2m.ErrPipelineConflict) {
		t.Fatalf("ParkJob sobre job failed: %v (se espera conflicto)", err)
	}
}

func TestMemoryStore_GetJobComputesChunksDegraded(t *testing.T) {
	ctx := context.Background()
	s := newChunkedStore(t, 3)

	// Healthy done chunk leaves ChunksDegraded at 0.
	if err := s.SaveChunkArtifacts(ctx, "chunk-000", strPtr("r0"), json.RawMessage(`{}`), nil, nil); err != nil {
		t.Fatalf("SaveChunkArtifacts healthy: %v", err)
	}
	job, err := s.GetJob(ctx, "job-1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.ChunksDegraded != 0 || job.ChunkCounts["done"] != 1 {
		t.Fatalf("after healthy chunk: chunks_degraded=%d chunk_counts=%v, want 0 and done=1", job.ChunksDegraded, job.ChunkCounts)
	}

	// Done chunk with non-empty reason_code increments ChunksDegraded and remains in chunk_counts["done"].
	if err := s.SaveChunkArtifacts(ctx, "chunk-001", strPtr("r1"), json.RawMessage(`{}`), strPtr("no_multiple_select_quality"), nil); err != nil {
		t.Fatalf("SaveChunkArtifacts degraded: %v", err)
	}
	job, err = s.GetJob(ctx, "job-1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.ChunksDegraded != 1 || job.ChunkCounts["done"] != 2 {
		t.Fatalf("after degraded chunk: chunks_degraded=%d chunk_counts=%v, want 1 and done=2", job.ChunksDegraded, job.ChunkCounts)
	}

	// Failed chunk with reason_code is counted under failed, not ChunksDegraded.
	if err := s.MarkChunkFailed(ctx, "chunk-002", "isolated", strPtr("digest_exhausted_quality")); err != nil {
		t.Fatalf("MarkChunkFailed: %v", err)
	}
	job, err = s.GetJob(ctx, "job-1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.ChunksDegraded != 1 || job.ChunkCounts["done"] != 2 || job.ChunkCounts["failed"] != 1 {
		t.Fatalf("after failed chunk: chunks_degraded=%d chunk_counts=%v, want degraded=1 done=2 failed=1", job.ChunksDegraded, job.ChunkCounts)
	}
}
