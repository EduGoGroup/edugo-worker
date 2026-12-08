package materialpipeline

import (
	"encoding/json"
	"strings"
	"testing"
)

func mc(text string) CandidatePayloadV1 {
	return CandidatePayloadV1{Version: 1, QuestionType: "multiple_choice", QuestionText: text,
		Options: []string{"a", "b", "c", "d"}, CorrectAnswer: json.RawMessage(`"a"`)}
}

func ms(text string) CandidatePayloadV1 {
	return CandidatePayloadV1{Version: 1, QuestionType: "multiple_select", QuestionText: text,
		Options: []string{"a", "b", "c", "d"}, CorrectAnswer: json.RawMessage(`["a","c"]`)}
}

func tf(text string) CandidatePayloadV1 {
	return CandidatePayloadV1{Version: 1, QuestionType: "true_false", QuestionText: text, CorrectAnswer: json.RawMessage(`"true"`)}
}

func short(text string) CandidatePayloadV1 {
	return CandidatePayloadV1{Version: 1, QuestionType: "short_answer", QuestionText: text, CorrectAnswer: json.RawMessage(`"agua"`)}
}

func open(text string) CandidatePayloadV1 {
	return CandidatePayloadV1{Version: 1, QuestionType: "open_ended", QuestionText: text, Explanation: "Debe mencionar: x"}
}

func texts(kept []ConsolidatedCandidate) []string {
	out := make([]string, len(kept))
	for i, k := range kept {
		out[i] = k.Candidate.QuestionText
	}
	return out
}

func TestConsolidate_JoinsTheListsInOrder(t *testing.T) {
	kept, discarded := Consolidate([]ProposedBatch{
		{RequestedType: "multiple_choice", Candidates: []CandidatePayloadV1{mc("m1")}},
		{RequestedType: "multiple_select", Candidates: []CandidatePayloadV1{ms("s1"), ms("s2")}},
		{RequestedType: "true_false", Candidates: []CandidatePayloadV1{tf("v1"), tf("v2")}},
		{RequestedType: "short_answer", Candidates: []CandidatePayloadV1{short("c1")}},
		{RequestedType: "open_ended", Candidates: []CandidatePayloadV1{open("a1")}},
	})
	if len(discarded) != 0 {
		t.Fatalf("nothing should be discarded: %+v", discarded)
	}
	if got := strings.Join(texts(kept), ","); got != "m1,s1,s2,v1,v2,c1,a1" {
		t.Fatalf("order %q, want m1,s1,s2,v1,v2,c1,a1", got)
	}
	for _, k := range kept {
		if _, err := ValidateCandidatePayload(k.Raw); err != nil {
			t.Errorf("kept raw %s does not validate: %v", k.Raw, err)
		}
	}
}

func TestConsolidate_DiscardsByContract(t *testing.T) {
	broken := tf("sin respuesta")
	broken.CorrectAnswer = nil
	kept, discarded := Consolidate([]ProposedBatch{
		{RequestedType: "true_false", Candidates: []CandidatePayloadV1{broken, tf("buena")}},
	})
	if got := strings.Join(texts(kept), ","); got != "buena" {
		t.Fatalf("kept %q", got)
	}
	if len(discarded) != 1 || discarded[0].Index != 0 || discarded[0].RequestedType != "true_false" ||
		!strings.Contains(discarded[0].Reason, "correct_answer") {
		t.Fatalf("discarded %+v", discarded)
	}
}

// A candidate that keeps the contract but is not of the asked type goes away: each call
// answers only for its own type.
func TestConsolidate_DiscardsAnotherType(t *testing.T) {
	kept, discarded := Consolidate([]ProposedBatch{
		{RequestedType: "short_answer", Candidates: []CandidatePayloadV1{tf("colada"), short("pedida")}},
	})
	if got := strings.Join(texts(kept), ","); got != "pedida" {
		t.Fatalf("kept %q", got)
	}
	if len(discarded) != 1 || discarded[0].QuestionType != "true_false" || !strings.HasPrefix(discarded[0].Reason, DiscardWrongType) {
		t.Fatalf("discarded %+v", discarded)
	}
}

func TestConsolidate_EmptyLists(t *testing.T) {
	for name, batches := range map[string][]ProposedBatch{
		"no batches":        nil,
		"all empty":         {{RequestedType: "true_false"}, {RequestedType: "open_ended", Candidates: []CandidatePayloadV1{}}},
		"one empty, one ok": {{RequestedType: "true_false"}, {RequestedType: "open_ended", Candidates: []CandidatePayloadV1{open("a")}}},
	} {
		kept, discarded := Consolidate(batches)
		if kept == nil || discarded == nil {
			t.Errorf("%s: an empty result is an empty list, not nil", name)
		}
		want := 0
		if name == "one empty, one ok" {
			want = 1
		}
		if len(kept) != want || len(discarded) != 0 {
			t.Errorf("%s: kept %d, discarded %d", name, len(kept), len(discarded))
		}
	}
}
