package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

type verdictOrderFakeProvider struct {
	llm.LLMProvider
	critOuts []llm.ReviewResult
	critErrs []error
	critIdx  int
	pairOuts []llm.ReviewResult
	pairErrs []error
	pairIdx  int
}

func (f *verdictOrderFakeProvider) CheckCriterion(_ context.Context, _ llm.CriterionCheckRequest) (llm.ReviewResult, error) {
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

func (f *verdictOrderFakeProvider) JudgePairEquivalence(_ context.Context, _ llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	i := f.pairIdx
	f.pairIdx++
	var err error
	if i < len(f.pairErrs) {
		err = f.pairErrs[i]
	}
	if i < len(f.pairOuts) {
		return f.pairOuts[i], err
	}
	return llm.ReviewResult{}, err
}

func TestAuditProvider_CountsVerdictFirst(t *testing.T) {
	boom := errors.New("provider error")
	fake := &verdictOrderFakeProvider{
		critOuts: []llm.ReviewResult{
			{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct","score":1,"feedback":"ok"}`)},
			{Verdict: llm.VerdictCorrect, Raw: json.RawMessage("\n  { \"verdict\" : \"correct\", \"score\": 1, \"feedback\": \"espaciado\" }")},
			{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"feedback":"ok","score":1,"verdict":"correct"}`)},
			{Verdict: llm.VerdictCorrect, Raw: nil},
			{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`["not-an-object"]`)},
			{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct","score":1,"feedback":"con error"}`)},
		},
		critErrs: []error{nil, nil, nil, nil, nil, boom},
		pairOuts: []llm.ReviewResult{
			{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct","score":1,"feedback":"par verdict primero"}`)},
			{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"feedback":"par feedback primero","score":1,"verdict":"correct"}`)},
			{Verdict: llm.VerdictCorrect, Raw: nil},
			{Verdict: llm.VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct","score":1,"feedback":"par con error"}`)},
		},
		pairErrs: []error{nil, nil, nil, boom},
	}

	audit := &auditProvider{LLMProvider: fake}
	ctx := context.Background()

	for range fake.critOuts {
		_, _ = audit.CheckCriterion(ctx, llm.CriterionCheckRequest{})
	}
	for range fake.pairOuts {
		_, _ = audit.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{})
	}

	if audit.criterionVerdictFirst != 2 {
		t.Errorf("criterionVerdictFirst = %d, want 2", audit.criterionVerdictFirst)
	}
	if audit.pairVerdictFirst != 1 {
		t.Errorf("pairVerdictFirst = %d, want 1", audit.pairVerdictFirst)
	}

	table := bankTable([]bankCaseRun{
		{Kind: "long", Category: "long_criteria", Outcome: bankHit, CriterionVerdictFirst: 2},
		{Kind: "long", Category: "long_criteria", Outcome: bankHit, CriterionVerdictFirst: 3},
		{Kind: "short", Category: "list", Outcome: bankHit, PairVerdictFirst: 1},
	})
	if len(table) != 2 {
		t.Fatalf("se esperaban 2 filas, hubo %d", len(table))
	}
	if table[0].CriterionVerdictFirst != 5 || table[0].PairVerdictFirst != 0 {
		t.Errorf("fila long_criteria: %+v", table[0])
	}
	if table[1].PairVerdictFirst != 1 || table[1].CriterionVerdictFirst != 0 {
		t.Errorf("fila list: %+v", table[1])
	}
}
