package reduce

import (
	"context"
	"fmt"
	"reflect"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-shared/textmatch"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// devAggregateSourceIdeas is the aggregate as it was on dev before this HU (no status
// filter at all), kept verbatim as the oracle the relevance prompt must not drift from.
func devAggregateSourceIdeas(records []m2m.CandidateRecord) []string {
	seen := make(map[string]struct{})
	var out []string
	for i := range records {
		payload, err := materialpipeline.ValidateCandidatePayload(records[i].Payload)
		if err != nil || payload == nil {
			continue
		}
		for _, idea := range payload.SourceIdeas {
			key := textmatch.Normalize(idea)
			if key == "" {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, idea)
		}
	}
	return out
}

// Candidates dropped by dedupe or by relevance (with their score) keep feeding the
// aggregate exactly as on dev: dedupe runs before relevance, and relevance drops always
// carry their score, so excluding them would shift the prompt sample.
func TestAggregateSourceIdeas_MatchesDevForDedupeAndRelevanceDrops(t *testing.T) {
	cand := candRecord("c1", 0, "short_answer", "q live", "r", nil, []string{"idea live"})
	sel := candRecord("s1", 1, "short_answer", "q sel", "r", nil, []string{"idea selected"})
	sel.Status = statusSelected
	dropIrr := candRecord("d1", 2, "short_answer", "q irr", "r", nil, []string{"idea dropped irr"})
	dropIrr.Status = statusDroppedIrrelevant
	low := 0.1
	dropIrr.Score = &low
	dropDup := candRecord("d2", 3, "short_answer", "q dup", "r", nil, []string{"idea dropped dup"})
	dropDup.Status = statusDroppedDup

	records := []m2m.CandidateRecord{cand, sel, dropIrr, dropDup}
	want := []string{"idea live", "idea selected", "idea dropped irr", "idea dropped dup"}
	got := aggregateSourceIdeas(records)
	if !reflect.DeepEqual(got, devAggregateSourceIdeas(records)) || !reflect.DeepEqual(got, want) {
		t.Fatalf("aggregateSourceIdeas = %v, quiero el agregado de dev %v", got, want)
	}
}

// A candidate the verifier rejected (dropped_irrelevant without a score) is the only one
// that stays out: it never reached learning before this HU, so it never fed the prompt.
func TestAggregateSourceIdeas_ExcludesVerifierRejected(t *testing.T) {
	cand := candRecord("c1", 0, "short_answer", "q live", "r", nil, []string{"idea live"})
	verifierRejected := candRecord("v1", 1, "short_answer", "q rejected", "r", nil, []string{"idea rejected"})
	verifierRejected.Status = statusDroppedIrrelevant
	dropDup := candRecord("d2", 2, "short_answer", "q dup", "r", nil, []string{"idea dropped dup"})
	dropDup.Status = statusDroppedDup

	records := []m2m.CandidateRecord{cand, verifierRejected, dropDup}
	want := []string{"idea live", "idea dropped dup"}
	if got := aggregateSourceIdeas(records); !reflect.DeepEqual(got, want) {
		t.Fatalf("aggregateSourceIdeas = %v, want %v", got, want)
	}

	var seenIdeas []string
	judge := &fakeRelevanceJudge{fn: func(req llm.RelevanceRequest) (llm.RelevanceResult, error) {
		seenIdeas = req.MainIdeas
		return llm.RelevanceResult{Score: 0.9}, nil
	}}
	store := &fakeStore{records: records}
	if _, err := NewRelevancePass(store, judge, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{}).Run(context.Background(), "job-1"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !reflect.DeepEqual(seenIdeas, want) {
		t.Fatalf("prompt MainIdeas = %v, want %v", seenIdeas, want)
	}
}

func relevanceResumeRecords() []m2m.CandidateRecord {
	var out []m2m.CandidateRecord
	for i := 1; i <= 4; i++ {
		out = append(out, candRecord(fmt.Sprintf("c%d", i), i-1, "short_answer", fmt.Sprintf("p%d", i), "r", nil,
			[]string{fmt.Sprintf("idea %d", i)}))
	}
	return out
}

// Resuming relevance after a park, with a candidate the first run already dropped by
// relevance (with its score), sends the judge the same ideas as the run that never parked.
func TestRelevance_ResumeAfterParkSendsSameIdeasAsUninterruptedRun(t *testing.T) {
	scoreFor := func(q string) float64 {
		if q == "p1" {
			return 0.1 // below RelevanceMin: dropped_irrelevant with its score
		}
		return 0.9
	}

	straight := map[string][]string{}
	judgeA := &fakeRelevanceJudge{fn: func(req llm.RelevanceRequest) (llm.RelevanceResult, error) {
		straight[req.QuestionText] = req.MainIdeas
		return llm.RelevanceResult{Score: scoreFor(req.QuestionText)}, nil
	}}
	storeA := &fakeStore{records: relevanceResumeRecords()}
	if _, err := NewRelevancePass(storeA, judgeA, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{}).Run(context.Background(), "job-1"); err != nil {
		t.Fatalf("corrida sin aparcar: %v", err)
	}

	resumed := map[string][]string{}
	failP3 := true
	judgeB := &fakeRelevanceJudge{fn: func(req llm.RelevanceRequest) (llm.RelevanceResult, error) {
		if failP3 && req.QuestionText == "p3" {
			return llm.RelevanceResult{}, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
		}
		resumed[req.QuestionText] = req.MainIdeas
		return llm.RelevanceResult{Score: scoreFor(req.QuestionText)}, nil
	}}
	storeB := &fakeStore{records: relevanceResumeRecords()}
	passB := NewRelevancePass(storeB, judgeB, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{})
	if _, err := passB.Run(context.Background(), "job-1"); err == nil {
		t.Fatal("la primera corrida debía aparcar en p3")
	}
	if st := statusByID(storeB); st["c1"] != statusDroppedIrrelevant || scoreByID(storeB)["c1"] == nil {
		t.Fatalf("c1 debía quedar dropped_irrelevant con puntaje antes de reanudar: %v", st)
	}
	failP3 = false
	if _, err := passB.Run(context.Background(), "job-1"); err != nil {
		t.Fatalf("reanudación: %v", err)
	}

	if len(straight) != 4 || !reflect.DeepEqual(resumed, straight) {
		t.Fatalf("las ideas del prompt cambian al reanudar:\nsin aparcar=%v\nreanudada=%v", straight, resumed)
	}
}
