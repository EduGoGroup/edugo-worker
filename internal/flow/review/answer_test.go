package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/flow/prep"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

const (
	threeCriteriaPrep = `{"version":1,"question_type":"open_ended","question_intent":"medir algo",` +
		`"main_ideas":["idea"],"criteria":["menciona el sol","menciona el agua","menciona la tierra"]}`
	twoCriteriaPrep = `{"version":1,"question_type":"open_ended","question_intent":"medir algo",` +
		`"main_ideas":["idea"],"criteria":["menciona el sol","menciona el agua"]}`
)

func criteriaAnswer(id, prep string) m2m.PendingAnswer {
	a := openAnswer(id)
	a.LLMPrep = json.RawMessage(prep)
	return a
}

func listAnswer(id, student string) m2m.PendingAnswer {
	return m2m.PendingAnswer{
		AnswerID: id, QuestionID: "q-" + id, QuestionType: llm.QuestionTypeShortAnswer,
		QuestionText: "¿Cuáles países formaron la Gran Colombia?", ExpectedAnswer: "Ecuador, Venezuela y Colombia",
		StudentAnswer: student, Points: 3, LLMPrep: json.RawMessage(captureListPrep),
	}
}

// Case C · criteria: the 2nd criterion is invalid twice; ideas + 1 + 2 calls, the mark is
// check_criterion_quality and the 3rd criterion is not asked.
func TestReviewFlowC_CriterionExhaustedStopsTheAnswer(t *testing.T) {
	model := newFakeModel(map[string][]scriptedReply{
		"check_criterion": {validCriterion, invalidCrit, invalidCrit, validCriterion},
	})
	r := newRig(t, newFakeLearning(criteriaAnswer("a1", threeCriteriaPrep)), model)
	process(t, r, reviewEvent(t, "attempt-1"))

	if got, want := model.ops(), []string{"extract_ideas", "check_criterion", "check_criterion", "check_criterion"}; !slices.Equal(got, want) {
		t.Fatalf("llamadas %v, se esperaban %v", got, want)
	}
	if got, want := tempsText(model.temps()), []string{"nil", "nil", "nil", "0.3"}; !slices.Equal(got, want) {
		t.Fatalf("temperaturas %v, se esperaban %v", got, want)
	}
	if r.learning.marks["a1"] != "check_criterion_quality" || r.learning.writes != 0 {
		t.Fatalf("marcas=%v revisiones=%d", r.learning.marks, r.learning.writes)
	}
	assertOneReport(t, r, m2m.RescueCauseData, "quality", "check_criterion_quality")
}

// Case D · list: two items uncovered, the 1st pair invalid twice: 2 calls, the mark is
// judge_pair_quality and the 2nd pair is not asked.
func TestReviewFlowD_PairExhaustedStopsTheAnswer(t *testing.T) {
	model := newFakeModel(map[string][]scriptedReply{"judge_pair": {invalidVerdict}})
	r := newRig(t, newFakeLearning(listAnswer("a1", "Venezuela, Quito y Bogotá")), model)
	process(t, r, reviewEvent(t, "attempt-1", llm.QuestionTypeShortAnswer))

	if got, want := model.ops(), []string{"judge_pair", "judge_pair"}; !slices.Equal(got, want) {
		t.Fatalf("llamadas %v, se esperaban %v", got, want)
	}
	if r.learning.marks["a1"] != "judge_pair_quality" || r.learning.writes != 0 {
		t.Fatalf("marcas=%v revisiones=%d", r.learning.marks, r.learning.writes)
	}
	assertOneReport(t, r, m2m.RescueCauseData, "quality", "judge_pair_quality")
}

// Case G · ideas: the extraction fails by quality; 3 calls, the review is written and the
// degradation goes to the log (and to the result the harness measures).
func TestReviewFlowG_IdeasDegradeTheStep(t *testing.T) {
	model := newFakeModel(map[string][]scriptedReply{"extract_ideas": {{err: errQualityX}}})
	r := newRig(t, newFakeLearning(criteriaAnswer("a1", twoCriteriaPrep)), model)
	process(t, r, reviewEvent(t, "attempt-1"))

	assertCalls(t, r, 3)
	if r.learning.writes != 1 || len(r.learning.marks) != 0 {
		t.Fatalf("revisiones=%d marcas=%v", r.learning.writes, r.learning.marks)
	}
	lines := r.log.byMsg("answer revisada por LLM")
	if len(lines) != 1 || lines[0].fields["ideas"] != string(llm.IdeasFailed) {
		t.Fatalf("la línea del veredicto lleva la degradación: %+v", lines)
	}
	degraded := r.log.byMsg("extracción de ideas degradada")
	if len(degraded) != 1 || degraded[0].level != "warn" || degraded[0].fields["answer_id"] != "a1" ||
		degraded[0].fields["reason"] != "ideas_from_raw_answer_quality" ||
		!strings.Contains(fmt.Sprint(degraded[0].fields["error"]), errQualityX.Error()) {
		t.Fatalf("una línea del paso degradado, con su error: %+v", degraded)
	}
	// The lane does not log the degradation again: one line per degradation, with the error.
	if n := len(r.log.byMsg("extracción de ideas falló, se corrige con la respuesta cruda")); n != 0 {
		t.Fatalf("la degradación se loguea una sola vez, hubo %d líneas más", n)
	}
	assertNoReport(t, r)
}

// A service failure in the extraction parks the flow now (before, it degraded).
func TestReview_ExtractionServiceParks(t *testing.T) {
	model := newFakeModel(map[string][]scriptedReply{"extract_ideas": {{err: errRefused}}})
	r := newRig(t, newFakeLearning(criteriaAnswer("a1", twoCriteriaPrep)), model)
	process(t, r, reviewEvent(t, "attempt-1"))
	assertCalls(t, r, 1)
	assertOneReport(t, r, m2m.RescueCauseService, "service", "extract_ideas_service")
}

// Case H · unknown: an untranslated error twice; 2 calls and the mark is
// review_answer_unknown.
func TestReviewFlowH_UnknownErrorMarks(t *testing.T) {
	model := newFakeModel(map[string][]scriptedReply{"review_answer": {{err: errUntracked}}})
	r := newRig(t, newFakeLearning(openAnswer("a1")), model)
	process(t, r, reviewEvent(t, "attempt-1"))

	assertCalls(t, r, 2)
	if r.learning.marks["a1"] != "review_answer_unknown" {
		t.Fatalf("marcas=%v", r.learning.marks)
	}
	assertOneReport(t, r, m2m.RescueCauseData, "unknown", "review_answer_unknown")
}

// A blank answer is resolved by rule, without the model: 0 points and the fixed comment.
func TestReview_BlankAnswerByRule(t *testing.T) {
	a := openAnswer("a1")
	a.StudentAnswer = " ... "
	r := newRig(t, newFakeLearning(a), newFakeModel(nil))
	process(t, r, reviewEvent(t, "attempt-1"))
	assertCalls(t, r, 0)
	got := r.learning.reviewed["a1"]
	if got.PointsAwarded != 0 || got.Feedback != blankAnswerFeedback {
		t.Fatalf("revisión %+v", got)
	}
	lines := r.log.byMsg("answer revisada por LLM")
	if len(lines) != 1 || lines[0].fields["en_blanco_por_regla"] != true || lines[0].fields["provider"] != nil {
		t.Fatalf("línea %+v", lines)
	}
}

// An invalid prep is a step degradation: logged, and the answer goes to the global
// judgment.
func TestReview_InvalidPrepFallsToGlobal(t *testing.T) {
	a := openAnswer("a1")
	a.LLMPrep = json.RawMessage(`{"version":99}`)
	r := newRig(t, newFakeLearning(a), newFakeModel(nil))
	process(t, r, reviewEvent(t, "attempt-1"))
	if got := r.model.ops(); !slices.Equal(got, []string{"review_answer"}) || r.learning.writes != 1 {
		t.Fatalf("llamadas %v revisiones %d", got, r.learning.writes)
	}
	if len(r.log.byMsg("llm_prep inválido en pending answer, se ignora (flujo global)")) != 1 {
		t.Fatal("falta la línea del prep inválido")
	}
}

// The global number comes from the verdict (P8), scaled to the question's points.
func TestReview_GlobalPointsFromVerdict(t *testing.T) {
	r := newRig(t, newFakeLearning(openAnswer("a1")), newFakeModel(nil))
	process(t, r, reviewEvent(t, "attempt-1"))
	if got := r.learning.reviewed["a1"].PointsAwarded; got != 5 {
		t.Fatalf("parcial de 10 puntos = 5, salió %v", got)
	}
}

// A 400 of points (the model's points do not fit) marks write_review_quality; another 4xx
// marks write_review_data; neither ends in ChildFailed: the child waits for the teacher.
func TestReview_WriteRejected(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		reason string
	}{
		"puntos":   {fmt.Errorf("%w: 400", m2m.ErrPointsOutOfRange), "write_review_quality"},
		"otro 4xx": {fmt.Errorf("%w: 422", m2m.ErrLearningPermanent), "write_review_data"},
	} {
		t.Run(name, func(t *testing.T) {
			learning := newFakeLearning(openAnswer("a1"))
			learning.writeErr["a1"] = c.err
			r := newRig(t, learning, newFakeModel(nil))
			process(t, r, reviewEvent(t, "attempt-1"))
			if learning.marks["a1"] != c.reason || learning.writes != 0 {
				t.Fatalf("marcas=%v revisiones=%d", learning.marks, learning.writes)
			}

			// The child's own ending, before the record step: waiting, never failed.
			child := newFakeLearning(openAnswer("a1"))
			child.writeErr["a1"] = c.err
			cr := newRig(t, child, newFakeModel(nil))
			end := cr.flow.runChild(cr.executor, "attempt-1")(context.Background(), openAnswer("a1"))
			if end.State != flow.ChildWaiting || end.Step != StepWriteReview || string(end.Reason) != c.reason {
				t.Fatalf("el hijo espera a la docente con %s, salió %+v", c.reason, end)
			}
		})
	}
}

// No step of the child ends in ChildFailed: a data cause (an API 4xx) spends the tries
// and the answer goes to the teacher (precision of §7b).
func TestReview_ChildStepsNeverFailTheChild(t *testing.T) {
	dataErr := &statusErr{code: 400}
	cases := map[string]struct {
		answer m2m.PendingAnswer
		script map[string][]scriptedReply
		reason string
		ops    []string
	}{
		"review_answer": {openAnswer("a1"), map[string][]scriptedReply{"review_answer": {{err: dataErr}}}, "review_answer_data",
			[]string{"review_answer", "review_answer"}},
		"judge_pair": {listAnswer("a1", "Venezuela, Quito y Bogotá"), map[string][]scriptedReply{"judge_pair": {{err: dataErr}}}, "judge_pair_data",
			[]string{"judge_pair", "judge_pair"}},
		// The ideas, then the 1st criterion twice; the 2nd criterion is not asked.
		"check_criterion": {criteriaAnswer("a1", twoCriteriaPrep), map[string][]scriptedReply{"check_criterion": {{err: dataErr}}}, "check_criterion_data",
			[]string{"extract_ideas", "check_criterion", "check_criterion"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, newFakeLearning(c.answer), newFakeModel(c.script), withExecutor(func(ex *Executor) {
				ex.Cause = dataTranslator{}
			}))
			out, end := resolveAnswer(context.Background(), r.eng, r.executor, c.answer, r.log)
			if end == nil || end.State != flow.ChildWaiting || string(end.Reason) != c.reason {
				t.Fatalf("se esperaba en espera con %s, salió %+v (%+v)", c.reason, end, out)
			}
			if got := r.model.ops(); !slices.Equal(got, c.ops) {
				t.Fatalf("un 4xx también gasta los dos intentos: llamadas %v, se esperaban %v", got, c.ops)
			}
		})
	}
	// The extraction degrades on data too (its row is step: degraded).
	a := criteriaAnswer("a1", twoCriteriaPrep)
	r := newRig(t, newFakeLearning(a), newFakeModel(map[string][]scriptedReply{"extract_ideas": {{err: dataErr}}}),
		withExecutor(func(ex *Executor) { ex.Cause = dataTranslator{} }))
	if _, end := resolveAnswer(context.Background(), r.eng, r.executor, a, r.log); end != nil {
		t.Fatalf("la extracción con dato se degrada y la respuesta sigue: %+v", end)
	}
}

// statusErr and dataTranslator stand for the API adapter: a 4xx is data.
type statusErr struct{ code int }

func (e *statusErr) Error() string { return fmt.Sprintf("status %d", e.code) }

type dataTranslator struct{}

func (dataTranslator) Cause(_ context.Context, err error) flow.Cause {
	var se *statusErr
	if errors.As(err, &se) {
		return flow.CauseData
	}
	if errors.Is(err, llm.ErrLLMQuality) {
		return flow.CauseQuality
	}
	return flow.CauseUnknown
}

// The record step writes only for a child waiting for the teacher: a failed or finished
// child writes no mark (§7b).
func TestReview_MarkStepOnlyForWaiting(t *testing.T) {
	for state, want := range map[flow.ChildState]bool{
		flow.ChildWaiting: true, flow.ChildFailed: false, flow.ChildDone: false, flow.ChildDegraded: false,
	} {
		learning := newFakeLearning(openAnswer("a1"))
		r := newRig(t, learning, newFakeModel(nil))
		marks := map[string]string{}
		st := flow.Run(context.Background(), r.eng, Kind, r.flow.markStep("attempt-1", marks), flow.Ended[m2m.PendingAnswer]{
			Child: openAnswer("a1"), End: flow.ChildEnd{State: state, Step: StepReviewAnswer, Reason: "review_answer_quality"}})
		if st.Effect != flow.Proceed {
			t.Fatalf("estado %d: el registro sigue, salió %+v", state, st)
		}
		wrote := learning.markWrites == 1 && marks["a1"] == "review_answer_quality"
		none := learning.markWrites == 0 && len(marks) == 0
		if (want && !wrote) || (!want && !none) {
			t.Fatalf("estado %d: escrituras=%d marcas=%v, se esperaba marca=%v", state, learning.markWrites, marks, want)
		}
	}
}

// rigWithChildExhausted builds the rig on the default policy with review_answer's
// on_exhausted changed to child: <state> (a valid overlay).
func rigWithChildExhausted(t *testing.T, learning *fakeLearning, model *fakeModel, state string) *rig {
	t.Helper()
	r := newRig(t, learning, model)
	raw, err := os.ReadFile("../../policy/default.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	steps := doc["flows"].(map[string]any)["review"].(map[string]any)["steps"].(map[string]any)
	steps["review_answer"].(map[string]any)["on_exhausted"] = map[string]any{"child": state, "reason": "review_answer"}
	patched, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	pol, _, err := policy.Parse(patched)
	if err != nil {
		t.Fatalf("la política con child: %s es válida: %v", state, err)
	}
	r.eng, err = flow.New(pol, []flow.Spec{material.Spec(), Spec(), prep.Spec()}, flow.WithClock(r.clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	lock, _ := pol.Lock(string(Kind))
	r.flow, err = New(Config{
		Engine: r.eng, Settings: r.settings, Learning: learning, Reporter: r.reporter,
		Executors: map[string]Executor{schoolsettings.ReviewModeLocal: r.executor},
		Lock:      lock, Clock: r.clock.Now, Logger: r.log,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A child that ends failed or degraded (only possible with a policy overlay: childResult
// closes the Fatal path) would leave the answer with neither review nor mark: the flow
// fails with the step's reason instead of closing as complete or with an empty reason.
func TestReview_FailedOrDegradedChildFailsTheFlow(t *testing.T) {
	for _, state := range []string{"failed", "degraded"} {
		t.Run(state, func(t *testing.T) {
			learning := newFakeLearning(openAnswer("a1"))
			model := newFakeModel(map[string][]scriptedReply{"review_answer": {invalidVerdict}})
			r := rigWithChildExhausted(t, learning, model, state)
			process(t, r, reviewEvent(t, "attempt-1"))

			assertCalls(t, r, 2)
			if learning.writes != 0 || learning.markWrites != 0 || learning.releases != 1 || learning.finalizes != 0 {
				t.Fatalf("revisiones=%d marcas=%d release=%d finalize=%d",
					learning.writes, learning.markWrites, learning.releases, learning.finalizes)
			}
			assertOneReport(t, r, m2m.RescueCauseData, "quality", "review_answer_quality")
			if lines := r.log.byMsg("flujo fallido"); len(lines) != 1 || lines[0].fields["reason"] != "review_answer_quality" {
				t.Fatalf("línea del flujo fallido %+v", lines)
			}
		})
	}
}
