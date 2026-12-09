package review

import (
	"context"
	"errors"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// ReviewAnswerLane picks the lane by the prep, like the flow, and fills lane and calls.
func TestReviewAnswerLane_ChoosesLane(t *testing.T) {
	blank := openAnswer("a4")
	blank.StudentAnswer = ""
	cases := []struct {
		name  string
		ans   m2m.PendingAnswer
		lane  ReviewLane
		calls int
	}{
		{"global", openAnswer("a1"), ReviewLaneGlobal, 1},
		{"lista", listAnswer("a2", "Ecuador Venezuela y Colombia"), ReviewLaneList, 0},
		{"criterios", criteriaAnswer("a3", twoCriteriaPrep), ReviewLaneCriteria, 3},
		{"en blanco", blank, ReviewLaneBlankRule, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, newFakeLearning(), newFakeModel(nil))
			out, err := ReviewAnswerLane(context.Background(), r.eng, r.executor, c.ans, r.log)
			if err != nil || out.Lane != c.lane || out.LLMCalls != c.calls {
				t.Fatalf("err=%v carril=%s llamadas=%d", err, out.Lane, out.LLMCalls)
			}
		})
	}
}

// An exhausted answer returns a *StopError with the engine's ending: the harness counts
// it apart by its cause, never as a «no».
func TestReviewAnswerLane_StopError(t *testing.T) {
	r := newRig(t, newFakeLearning(), newFakeModel(map[string][]scriptedReply{"review_answer": {invalidVerdict}}))
	out, err := ReviewAnswerLane(context.Background(), r.eng, r.executor, openAnswer("a1"), r.log)
	var se *StopError
	if !errors.As(err, &se) || se.End.State != flow.ChildWaiting || se.End.Cause != flow.CauseQuality ||
		se.End.Reason != "review_answer_quality" || !errors.Is(err, llm.ErrLLMQuality) {
		t.Fatalf("se esperaba una parada de calidad: %v", err)
	}
	if out.Lane != ReviewLaneGlobal || out.LLMCalls != 2 {
		t.Fatalf("carril=%s llamadas=%d", out.Lane, out.LLMCalls)
	}
}

// A service failure stops the lane as parked.
func TestReviewAnswerLane_ServiceParks(t *testing.T) {
	r := newRig(t, newFakeLearning(), newFakeModel(map[string][]scriptedReply{"review_answer": {{err: errRefused}}}))
	_, err := ReviewAnswerLane(context.Background(), r.eng, r.executor, openAnswer("a1"), r.log)
	var se *StopError
	if !errors.As(err, &se) || se.End.State != flow.ChildParked || se.End.Reason != "review_answer_service" {
		t.Fatalf("se esperaba aparcar: %v", err)
	}
}

// In api mode the retry's temperature does not travel; the step says so in its log.
func TestReviewAnswerLane_APIRetryNote(t *testing.T) {
	r := newRig(t, newFakeLearning(), newFakeModel(map[string][]scriptedReply{"review_answer": {invalidVerdict, validOpen}}),
		withExecutor(func(ex *Executor) { ex.Mode = modeAPI }))
	if _, err := ReviewAnswerLane(context.Background(), r.eng, r.executor, openAnswer("a1"), r.log); err != nil {
		t.Fatal(err)
	}
	if len(r.log.byMsg("reintento por API sin temperatura propia (el proveedor no la envía)")) != 1 {
		t.Fatal("falta la línea del reintento por API")
	}
}
