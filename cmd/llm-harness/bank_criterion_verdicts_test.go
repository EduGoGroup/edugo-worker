package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/bootstrap"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

type criterionVerdictsFakeProvider struct {
	llm.LLMProvider
	ideas    []string
	critOuts []llm.ReviewResult
	critErrs []error
	critIdx  int
}

func (f *criterionVerdictsFakeProvider) ExtractIdeas(_ context.Context, _ llm.ExtractIdeasRequest) ([]string, error) {
	return f.ideas, nil
}

func (f *criterionVerdictsFakeProvider) CheckCriterion(_ context.Context, _ llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	i := f.critIdx
	f.critIdx++
	var err error
	if i < len(f.critErrs) {
		err = f.critErrs[i]
	}
	if i < len(f.critOuts) {
		return f.critOuts[i], err
	}
	return llm.ReviewResult{}, err
}

func TestAuditProvider_RecordsCriterionVerdicts(t *testing.T) {
	t.Run("en orden y un criterio con error no suma", func(t *testing.T) {
		boom := errors.New("provider error")
		fake := &criterionVerdictsFakeProvider{
			critOuts: []llm.ReviewResult{
				{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct"}`)},
				{Verdict: llm.VerdictIncorrect, Raw: json.RawMessage(`{"verdict":"incorrect"}`)},
				{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct"}`)},
				{Verdict: llm.VerdictIncorrect, Raw: json.RawMessage(`{"verdict":"incorrect"}`)},
			},
			critErrs: []error{nil, nil, boom, nil},
		}

		audit := &auditProvider{LLMProvider: fake}
		ctx := context.Background()
		for range fake.critOuts {
			_, _ = audit.CheckCriterion(ctx, llm.CriterionCheckRequest{})
		}

		want := []string{"correct", "incorrect", "incorrect"}
		if !reflect.DeepEqual(audit.criterionVerdicts, want) {
			t.Fatalf("criterionVerdicts = %v, esperaba %v", audit.criterionVerdicts, want)
		}
	})

	t.Run("el caso guarda criterion_verdicts en orden", func(t *testing.T) {
		fake := &criterionVerdictsFakeProvider{
			ideas: []string{"idea 1"},
			critOuts: []llm.ReviewResult{
				{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct"}`)},
				{Verdict: llm.VerdictIncorrect, Raw: json.RawMessage(`{"verdict":"incorrect"}`)},
				{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct"}`)},
			},
		}
		log := logger.NewSlogAdapter(slog.New(slog.NewTextHandler(io.Discard, nil)))
		c := bankCase{
			ID:       "case-1",
			Kind:     "long",
			Category: "long_criteria",
			Question: "Explica el proceso.",
			Expected: "Respuesta esperada.",
			Student:  "Respuesta del alumno.",
			Label:    "partial",
			LLMPrep:  json.RawMessage(`{"version":1,"question_type":"open_ended","question_intent":"i","main_ideas":["m"],"criteria":["c1","c2","c3"]}`),
		}

		r := runBankCase(testBankEngine(t), fake, ollama.NewTranslator(nil, nil), c, log, nil)
		if r.Error != "" {
			t.Fatalf("runBankCase devolvió error inesperado: %s", r.Error)
		}
		want := []string{"correct", "incorrect", "correct"}
		if !reflect.DeepEqual(r.CriterionVerdicts, want) {
			t.Fatalf("r.CriterionVerdicts = %v, esperaba %v", r.CriterionVerdicts, want)
		}
	})

	t.Run("en el caso un criterio con error no suma a criterion_verdicts", func(t *testing.T) {
		boom := errors.New("connection refused")
		fake := &criterionVerdictsFakeProvider{
			ideas: []string{"idea 1"},
			critOuts: []llm.ReviewResult{
				{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct"}`)},
				{},
			},
			// The engine retries an untranslated error once (unknown_cause.attempts):
			// both attempts of the 2nd criterion fail.
			critErrs: []error{nil, boom, boom},
		}
		log := logger.NewSlogAdapter(slog.New(slog.NewTextHandler(io.Discard, nil)))
		c := bankCase{
			ID:       "case-err",
			Kind:     "long",
			Category: "long_criteria",
			Question: "Explica el proceso.",
			Expected: "Respuesta esperada.",
			Student:  "Respuesta del alumno.",
			Label:    "partial",
			LLMPrep:  json.RawMessage(`{"version":1,"question_type":"open_ended","question_intent":"i","main_ideas":["m"],"criteria":["c1","c2"]}`),
		}

		r := runBankCase(testBankEngine(t), fake, ollama.NewTranslator(nil, nil), c, log, nil)
		if r.Error == "" {
			t.Fatalf("se esperaba error en el caso cuando falla un criterio")
		}
		want := []string{"correct"}
		if !reflect.DeepEqual(r.CriterionVerdicts, want) {
			t.Fatalf("r.CriterionVerdicts = %v, esperaba %v", r.CriterionVerdicts, want)
		}
	})
}

// testBankEngine is the engine the bank uses, with the default policy.
func testBankEngine(t *testing.T) *flow.Engine {
	t.Helper()
	eng, err := flow.New(policy.Default(), bootstrap.FlowSpecs())
	if err != nil {
		t.Fatalf("flow.New: %v", err)
	}
	return eng
}
