package llm

import "testing"

// TestCallKinds_ClosedList pins the closed list and its order: HU-MINT.1 caps by these
// names, and the review ones repeat the `op` of the review log line.
func TestCallKinds_ClosedList(t *testing.T) {
	want := []string{
		"generate_assessment", "review_answer", "prepare_question", "judge_pair", "check_criterion",
		"extract_ideas", "score_relevance", "digest_summary", "digest_ideas",
		"propose_multiple_choice", "propose_multiple_select", "propose_true_false", "propose_short_answer", "propose_open_ended", "verify_candidate",
		"embed",
	}
	got := CallKinds()
	if len(got) != len(want) {
		t.Fatalf("expected %d kinds, got %d", len(want), len(got))
	}
	seen := map[CallKind]bool{}
	for i, k := range got {
		if string(k) != want[i] {
			t.Errorf("kind %d: %q, want %q", i, k, want[i])
		}
		if seen[k] {
			t.Errorf("repeated kind %q", k)
		}
		seen[k] = true
	}
}
