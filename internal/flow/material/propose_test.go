package material

import (
	"context"
	"encoding/json"
	"fmt"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

func TestFlow_OneTypeExhaustedKeepsOthers(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1")

	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType == "multiple_select" {
			return nil, ollama.ErrRepeatLimit
		}
		return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.provider.proposeCalls) != 6 {
		t.Fatalf("proposeCalls = %d, quiero 6 (2 de multiple_select + 1×4)", len(h.provider.proposeCalls))
	}
	if ms := h.provider.proposeCallsForType("multiple_select"); len(ms) != 2 {
		t.Fatalf("multiple_select calls = %d, quiero 2", len(ms))
	}
	for _, qt := range []string{"multiple_choice", "true_false", "short_answer", "open_ended"} {
		if got := len(h.provider.proposeCallsForType(qt)); got != 1 {
			t.Fatalf("%s calls = %d, quiero 1", qt, got)
		}
	}
	if len(h.store.savedArtifacts) != 1 {
		t.Fatalf("savedArtifacts = %d, quiero 1", len(h.store.savedArtifacts))
	}
	saved := h.store.savedArtifacts[0]
	if saved.reasonCode == nil || *saved.reasonCode != "no_multiple_select_quality" {
		t.Fatalf("chunk reason_code = %v, quiero no_multiple_select_quality", saved.reasonCode)
	}
	if len(saved.candidates) != 4 {
		t.Fatalf("debían guardarse las 4 candidatas de los otros tipos, got %d", len(saved.candidates))
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome == nil || *h.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded || h.store.deliverCalls[0].reasonCode != nil {
		t.Fatalf("job debía entregar degraded con reasonCode=nil: %+v", h.store.deliverCalls)
	}
}

func TestFlow_MixedCausesSayMixed(t *testing.T) {
	cases := []struct {
		name       string
		failTypes  map[string]error
		wantReason string
		wantCands  int
	}{
		{
			name: "dos tipos misma causa quality -> types_missed_quality",
			failTypes: map[string]error{
				"multiple_choice": ollama.ErrRepeatLimit,
				"multiple_select": ollama.ErrOutputCapped,
			},
			wantReason: string(ReasonTypesMissedQuality),
			wantCands:  3,
		},
		{
			name: "dos tipos causa distinta quality y time -> types_missed_mixed",
			failTypes: map[string]error{
				"multiple_choice": ollama.ErrRepeatLimit,
				"true_false":      context.DeadlineExceeded,
			},
			wantReason: string(ReasonTypesMissedMixed),
			wantCands:  3,
		},
		{
			name: "cuatro tipos agotados quality con uno vivo -> types_missed_quality",
			failTypes: map[string]error{
				"multiple_choice": ollama.ErrRepeatLimit,
				"multiple_select": ollama.ErrRepeatLimit,
				"true_false":      ollama.ErrRepeatLimit,
				"short_answer":    ollama.ErrRepeatLimit,
			},
			wantReason: string(ReasonTypesMissedQuality),
			wantCands:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			h.probeErr = nil
			setupPendingChunks(h, "c1")

			h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
				if err, ok := tc.failTypes[in.QuestionType]; ok {
					return nil, err
				}
				return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
			}

			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("Process falló: %v", err)
			}
			if len(h.store.savedArtifacts) != 1 {
				t.Fatalf("savedArtifacts = %d, quiero 1", len(h.store.savedArtifacts))
			}
			saved := h.store.savedArtifacts[0]
			if saved.reasonCode == nil || *saved.reasonCode != tc.wantReason {
				t.Fatalf("reason_code = %v, quiero %q", saved.reasonCode, tc.wantReason)
			}
			if len(saved.candidates) != tc.wantCands {
				t.Fatalf("candidatas guardadas = %d, quiero %d", len(saved.candidates), tc.wantCands)
			}
			if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome == nil || *h.store.deliverCalls[0].outcome != m2m.JobOutcomeDegraded || h.store.deliverCalls[0].reasonCode != nil {
				t.Fatalf("job debía entregar degraded con reasonCode=nil: %+v", h.store.deliverCalls)
			}
		})
	}
}

func TestFlow_ExhaustedTypesWithZeroValidCandidatesSayNoCandidates(t *testing.T) {
	t.Run("1 tipo agotado quality + 4 vacíos (validCount==0) -> no_candidates_quality", func(t *testing.T) {
		h := newTestHarness(t)
		setupPendingChunks(h, "c1")

		h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
			if in.QuestionType == "multiple_select" {
				return nil, ollama.ErrRepeatLimit
			}
			return []materialpipeline.CandidatePayloadV1{}, nil
		}

		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}
		if len(h.provider.verifyCalls) != 0 {
			t.Fatalf("verifyCalls = %d, quiero 0", len(h.provider.verifyCalls))
		}
		if len(h.store.savedArtifacts) != 1 {
			t.Fatalf("savedArtifacts = %d, quiero 1", len(h.store.savedArtifacts))
		}
		rc := h.store.savedArtifacts[0].reasonCode
		if rc == nil || *rc != string(ReasonNoCandidatesQuality) {
			t.Fatalf("chunk reason_code = %v, quiero %q", rc, ReasonNoCandidatesQuality)
		}
		if len(h.store.deliverCalls) != 0 || len(h.store.failCalls) != 1 || *h.store.failCalls[0].reasonCode != string(ReasonNoSelected) {
			t.Fatalf("sin candidatas válidas debía cerrar no_selected: deliver=%+v fail=%+v", h.store.deliverCalls, h.store.failCalls)
		}
	})

	t.Run("2 tipos agotados (quality+time) + 3 rechazadas por verificador (validCount==0) -> no_candidates_mixed", func(t *testing.T) {
		h := newTestHarness(t)
		h.probeErr = nil
		setupPendingChunks(h, "c1")

		h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
			switch in.QuestionType {
			case "multiple_choice":
				return nil, ollama.ErrRepeatLimit
			case "true_false":
				return nil, context.DeadlineExceeded
			default:
				return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
			}
		}
		h.provider.verifyFn = func(_ context.Context, _ int, _ llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
			return llm.VerifyUnsupported, nil
		}

		if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}
		if len(h.provider.verifyCalls) != 3 {
			t.Fatalf("verifyCalls = %d, quiero 3", len(h.provider.verifyCalls))
		}
		if len(h.store.savedArtifacts) != 1 {
			t.Fatalf("savedArtifacts = %d, quiero 1", len(h.store.savedArtifacts))
		}
		rc := h.store.savedArtifacts[0].reasonCode
		if rc == nil || *rc != string(ReasonNoCandidatesMixed) {
			t.Fatalf("chunk reason_code = %v, quiero %q", rc, ReasonNoCandidatesMixed)
		}
		if len(h.store.deliverCalls) != 0 || len(h.store.failCalls) != 1 || *h.store.failCalls[0].reasonCode != string(ReasonNoSelected) {
			t.Fatalf("sin candidatas válidas debía cerrar no_selected: deliver=%+v fail=%+v", h.store.deliverCalls, h.store.failCalls)
		}
	})
}

func TestFlow_EmptyListIsNotRetried(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1")

	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType == "short_answer" {
			return []materialpipeline.CandidatePayloadV1{}, nil
		}
		return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(h.provider.proposeCalls) != 5 {
		t.Fatalf("lista vacía no debe reintentarse: proposeCalls=%d, quiero 5", len(h.provider.proposeCalls))
	}
	if len(h.store.savedArtifacts) != 1 || h.store.savedArtifacts[0].reasonCode != nil {
		t.Fatalf("chunk debía quedar done sin reason_code: %+v", h.store.savedArtifacts)
	}
	if len(h.store.deliverCalls) != 1 || h.store.deliverCalls[0].outcome != nil {
		t.Fatalf("job debía entregar limpio (outcome nil): %+v", h.store.deliverCalls)
	}
}

func TestFlow_ServiceInThirdTypeParksWithoutSaving(t *testing.T) {
	h := newTestHarness(t)
	setupPendingChunks(h, "c1")

	h.provider.proposeFn = func(_ context.Context, _ int, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
		if in.QuestionType == "true_false" {
			return nil, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
		}
		return defaultCandidateForType(in.QuestionType, in.Artifacts.MainIdeas), nil
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("park por servicio debe devolver nil: %v", err)
	}
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 0 || h.store.parkCalls[0].reasonCode != "propose_true_false_service" {
		t.Fatalf("debía aparcar en phase 0 con propose_true_false_service: %+v", h.store.parkCalls)
	}
	if len(h.store.savedArtifacts) != 0 {
		t.Fatalf("no debía guardar artefactos antes de aparcar: %+v", h.store.savedArtifacts)
	}
	if len(h.store.failedChunks) != 0 {
		t.Fatalf("el chunk debía quedar pending (sin MarkChunkFailed): %+v", h.store.failedChunks)
	}
	if len(h.provider.proposeCalls) != 3 {
		t.Fatalf("proposeCalls = %d, quiero 3", len(h.provider.proposeCalls))
	}
	for _, qt := range []string{"multiple_choice", "multiple_select", "true_false"} {
		if got := len(h.provider.proposeCallsForType(qt)); got != 1 {
			t.Fatalf("%s calls = %d, quiero 1", qt, got)
		}
	}
	if len(h.provider.proposeCallsForType("short_answer")) != 0 || len(h.provider.proposeCallsForType("open_ended")) != 0 {
		t.Fatalf("no debía llamar al 4to/5to tipo tras caer el servicio en el 3ro")
	}
	if len(h.provider.verifyCalls) != 0 {
		t.Fatalf("no debía llamar al verificador tras caer el servicio")
	}
}

func defaultDigest(label string) *llm.DigestChunkResult {
	return &llm.DigestChunkResult{
		Artifacts: materialpipeline.ChunkArtifactsV1{
			Version: 1, ChunkTopic: "Tema " + label,
			MainIdeas: []string{"Idea principal " + label}, SecondaryIdeas: []string{"Idea secundaria " + label},
		},
		Summary: "Resumen breve " + label,
	}
}

func defaultCandidateForType(qt string, ideas []string) []materialpipeline.CandidatePayloadV1 {
	src := ideas
	if len(src) == 0 {
		src = []string{"Idea base"}
	}
	p := materialpipeline.CandidatePayloadV1{Version: 1, QuestionType: qt, SourceIdeas: src}
	switch qt {
	case "multiple_choice":
		p.QuestionText, p.Options, p.CorrectAnswer = "¿Pregunta mc sobre "+src[0]+"?", []string{"A", "B", "C", "D"}, json.RawMessage(`"A"`)
	case "multiple_select":
		p.QuestionText, p.Options, p.CorrectAnswer = "¿Pregunta ms sobre "+src[0]+"?", []string{"A", "B", "C", "D"}, json.RawMessage(`["A","B"]`)
	case "true_false":
		p.QuestionText, p.CorrectAnswer = "¿Afirmación tf sobre "+src[0]+"?", json.RawMessage(`"true"`)
	case "short_answer":
		p.QuestionText, p.CorrectAnswer = "¿Respuesta corta sobre "+src[0]+"?", json.RawMessage(`"respuesta"`)
	default:
		p.QuestionType, p.QuestionText, p.Explanation = "open_ended", "Explica "+src[0], "Rúbrica completa sobre "+src[0]
	}
	return []materialpipeline.CandidatePayloadV1{p}
}

func makeCandidateRecord(id, chunkID string, seq int, qt, qText string, score *float64, ideas ...string) m2m.CandidateRecord {
	c := defaultCandidateForType(qt, ideas)[0]
	c.QuestionText = qText
	raw, _ := json.Marshal(c)
	return m2m.CandidateRecord{
		ID: id, ChunkID: chunkID, ChunkSequence: seq, Payload: raw, Status: "candidate", Score: score,
	}
}
