package review

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// The behaviors of the deleted review processor's tests that the flow keeps
// (attempt_review_processor_test.go, attempt_review_turn_test.go, review_lane_test.go
// and review_metering_test.go on dev).

func shortNoPrep(id string) m2m.PendingAnswer {
	return m2m.PendingAnswer{
		AnswerID: id, QuestionID: "q-" + id, QuestionType: llm.QuestionTypeShortAnswer,
		QuestionText: "¿Capital del Perú?", ExpectedAnswer: "Lima", StudentAnswer: "lima", Points: 2,
	}
}

// A short answer without prep goes to the global judgment with the expected answer as it
// is, and only the global lane logs «revisión por juicio global».
func TestPreserved_ShortAnswerWithoutPrepIsGlobal(t *testing.T) {
	prov := newCapturingProvider(map[string][]scriptedReply{"review_answer": {validShort}})
	r := newRig(t, newFakeLearning(), newFakeModel(nil))
	ex := r.executor
	ex.Provider = prov
	out, err := ReviewAnswerLane(context.Background(), r.eng, ex, shortNoPrep("a1"), r.log)
	if err != nil || out.Lane != ReviewLaneGlobal || out.LLMCalls != 1 || len(prov.calls) != 1 {
		t.Fatalf("err=%v carril=%s llamadas=%d", err, out.Lane, out.LLMCalls)
	}
	var req llm.ReviewRequest
	if err := json.Unmarshal(prov.calls[0].Request, &req); err != nil || req.ExpectedAnswer != "Lima" {
		t.Fatalf("la respuesta esperada no cambia sin prep: %q (%v)", req.ExpectedAnswer, err)
	}
	if n := len(r.log.byMsg("revisión por juicio global")); n != 1 {
		t.Fatalf("una línea de juicio global, hubo %d", n)
	}

	for _, ans := range []m2m.PendingAnswer{listAnswer("a2", "Ecuador Venezuela y Colombia"), criteriaAnswer("a3", twoCriteriaPrep)} {
		other := newRig(t, newFakeLearning(), newFakeModel(nil))
		if _, err := ReviewAnswerLane(context.Background(), other.eng, other.executor, ans, other.log); err != nil {
			t.Fatal(err)
		}
		if n := len(other.log.byMsg("revisión por juicio global")); n != 0 {
			t.Fatalf("%s: la lista y los criterios no son juicio global (%d líneas)", ans.AnswerID, n)
		}
	}
}

// A short answer judged «partial» (valid shape, verdict not allowed) is not written: it
// spends its two tries and is marked for the teacher.
func TestPreserved_ShortAnswerPartialIsMarked(t *testing.T) {
	partial := scriptedReply{verdict: llm.VerdictPartial, score: 0.5, feedback: "x",
		raw: `{"feedback":"x","score":0.5,"verdict":"partial"}`}
	model := newFakeModel(map[string][]scriptedReply{"review_answer": {partial}})
	r := newRig(t, newFakeLearning(shortNoPrep("a1")), model)
	process(t, r, reviewEvent(t, "attempt-1", llm.QuestionTypeShortAnswer))
	assertCalls(t, r, 2)
	if r.learning.writes != 0 || r.learning.marks["a1"] != "review_answer_quality" {
		t.Fatalf("revisiones=%d marcas=%v", r.learning.writes, r.learning.marks)
	}
}

// The points written: the global number comes from the verdict, not the model's score;
// the criteria lane keeps its own score; the list lane counts its items.
func TestPreserved_PointsWritten(t *testing.T) {
	correctLow := scriptedReply{verdict: llm.VerdictCorrect, score: 0.3, feedback: "ok",
		raw: `{"feedback":"ok","score":0.3,"verdict":"correct"}`}
	cases := []struct {
		name   string
		ans    m2m.PendingAnswer
		script map[string][]scriptedReply
		types  string
		want   float64
	}{
		{"global: el veredicto manda", openAnswer("a1"),
			map[string][]scriptedReply{"review_answer": {correctLow}}, llm.QuestionTypeOpenEnded, 10},
		{"criterios: 2 de 3", criteriaAnswer("a1", threeCriteriaPrep),
			map[string][]scriptedReply{"check_criterion": {validCriterion, noCriterion, validCriterion}},
			llm.QuestionTypeOpenEnded, 0},
		{"lista: los tres", listAnswer("a1", "Ecuador Venezuela y Colombia"), nil, llm.QuestionTypeShortAnswer, 3},
		{"lista: un par rescata", listAnswer("a1", "Venezuela, Quito y Bogotá"),
			map[string][]scriptedReply{"judge_pair": {validPair}}, llm.QuestionTypeShortAnswer, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, newFakeLearning(c.ans), newFakeModel(c.script))
			process(t, r, reviewEvent(t, "attempt-1", c.types))
			got, ok := r.learning.reviewed["a1"]
			if !ok {
				t.Fatalf("no se escribió: marcas=%v", r.learning.marks)
			}
			want := c.want
			if c.name == "criterios: 2 de 3" {
				// The criteria lane's own score, scaled; never the verdict's fraction.
				lane, err := ReviewAnswerLane(context.Background(), r.eng, Executor{Mode: schoolsettings.ReviewModeLocal,
					Provider: newFakeModel(c.script), Cause: ollama.NewTranslator(nil, nil)}, c.ans, r.log)
				if err != nil {
					t.Fatal(err)
				}
				want = lane.Points
				if want == scaledPoints(verdictFraction(lane.Result.Verdict), c.ans.Points) {
					t.Fatalf("los criterios no deben dar el número del veredicto (%.2f)", want)
				}
			}
			if got.PointsAwarded != want {
				t.Fatalf("puntos %.2f, se esperaban %.2f", got.PointsAwarded, want)
			}
		})
	}
}

// The lock is released with its own context: it survives the message's cancellation and
// has its own short deadline.
func TestPreserved_ReleaseSurvivesCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	model := newFakeModel(nil)
	model.onCall = func(string) { cancel() }
	r := newRig(t, newFakeLearning(openAnswer("a1")), model)
	if err := r.flow.Process(ctx, reviewEvent(t, "attempt-1")); err != nil {
		t.Fatal(err)
	}
	l := r.learning
	if l.releases != 1 || l.releaseCtxErr != nil || l.releaseLeft <= 0 || l.releaseLeft > releaseClaimTimeout {
		t.Fatalf("release=%d ctxErr=%v quedaba=%s", l.releases, l.releaseCtxErr, l.releaseLeft)
	}
}

// A school with the review off never waits for the turn, nor claims.
func TestPreserved_OffSchoolNeverWaits(t *testing.T) {
	limiter, _ := watchedLimiter()
	busy, err := limiter.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer busy()
	off := fakeSettings{settings: settingsWith(schoolsettings.KeyReviewMode, schoolsettings.ReviewModeOff)}
	r := newRig(t, newFakeLearning(openAnswer("a1")), newFakeModel(nil), withSettings(off),
		withExecutor(func(ex *Executor) { ex.Turns = limiter }))
	// The context outlives the settings row (5 s); a wait for the busy turn would last it.
	ctx, cancelCtx := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelCtx()
	start := time.Now()
	if err := r.flow.Process(ctx, reviewEvent(t, "attempt-1")); err != nil {
		t.Fatal(err)
	}
	reps := r.reporter.all()
	if time.Since(start) > time.Second || r.learning.claims != 0 || len(reps) != 1 || reps[0].Kind != m2m.RescueKindNotApplicable {
		t.Fatalf("la escuela apagada no espera turno ni reclama: %s claims=%d avisos=%+v",
			time.Since(start), r.learning.claims, reps)
	}
}

// The turn is released on every exit: conflict, parked model, a learning failure.
func TestPreserved_TurnReleasedOnEveryExit(t *testing.T) {
	down := fmt.Errorf("list returned status 503: x")
	perm := fmt.Errorf("%w: status 400", m2m.ErrLearningPermanent)
	cases := map[string]func(*fakeLearning, *fakeModel){
		"409 del candado": func(l *fakeLearning, _ *fakeModel) {
			l.claimErr = fmt.Errorf("%w: {\"code\":%q}", m2m.ErrClaimConflict, claimConflictCodeActive)
		},
		"modelo caído":  func(_ *fakeLearning, m *fakeModel) { m.script["review_answer"] = []scriptedReply{{err: errRefused}} },
		"lista 5xx":     func(l *fakeLearning, _ *fakeModel) { l.pendingErr = down },
		"finalizar 4xx": func(l *fakeLearning, _ *fakeModel) { l.finalizeErr = perm },
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			limiter := inferencecap.New("local", 1, nil)
			learning, model := newFakeLearning(openAnswer("a1")), newFakeModel(nil)
			set(learning, model)
			r := newRig(t, learning, model, withExecutor(func(ex *Executor) { ex.Turns = limiter }))
			process(t, r, reviewEvent(t, "attempt-1"))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			release, err := limiter.Acquire(ctx)
			if err != nil {
				t.Fatalf("el turno debe quedar libre: %v", err)
			}
			release()
		})
	}
}

// The api mode selects its own executor through Process (the processor's teacher case
// ran with mode api).
func TestPreserved_APIModeSelectsItsExecutor(t *testing.T) {
	local, api := newFakeModel(nil), newFakeModel(nil)
	learning := newFakeLearning(openAnswer("a1"))
	r := newRig(t, learning, local)
	lock, _ := policy.Default().Lock(string(Kind))
	settings := fakeSettings{settings: settingsWith(schoolsettings.KeyReviewMode, schoolsettings.ReviewModeAPI,
		schoolsettings.KeyReviewFlow, schoolsettings.ReviewFlowTeacher)}
	f, err := New(Config{
		Engine: r.eng, Settings: settings, Learning: learning, Reporter: r.reporter,
		Executors: map[string]Executor{
			schoolsettings.ReviewModeLocal: r.executor,
			schoolsettings.ReviewModeAPI:   {Mode: schoolsettings.ReviewModeAPI, Provider: api, Cause: ollama.NewTranslator(nil, nil)},
		},
		Lock: lock, Clock: r.clock.Now, Logger: r.log,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Process(context.Background(), reviewEvent(t, "attempt-1")); err != nil {
		t.Fatal(err)
	}
	if len(api.ops()) != 1 || len(local.ops()) != 0 || learning.writes != 1 || learning.releases != 1 || learning.finalizes != 0 {
		t.Fatalf("api=%d local=%d revisiones=%d release=%d finalize=%d", len(api.ops()), len(local.ops()),
			learning.writes, learning.releases, learning.finalizes)
	}
}

// Each model call leaves one DEBUG line with its op, ok and duration_ms (an integer of
// milliseconds); a call that failed says ok=false.
func TestPreserved_PerCallLine(t *testing.T) {
	cases := map[string]struct {
		script map[string][]scriptedReply
		ok     []bool
	}{
		"todas bien":        {nil, []bool{true, true, true}},
		"la extracción cae": {map[string][]scriptedReply{"extract_ideas": {{err: errQualityX}}}, []bool{false, true, true}},
	}
	ops := []string{"extract_ideas", "check_criterion", "check_criterion"}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, newFakeLearning(criteriaAnswer("a1", twoCriteriaPrep)), newFakeModel(c.script))
			process(t, r, reviewEvent(t, "attempt-1"))
			lines := r.log.byMsg("llamada al modelo en revisión")
			if len(lines) != len(ops) {
				t.Fatalf("líneas por llamada = %d, se esperaban %d", len(lines), len(ops))
			}
			for i, l := range lines {
				if l.level != "debug" || l.fields["op"] != ops[i] || l.fields["ok"] != c.ok[i] || l.fields["answer_id"] != "a1" {
					t.Fatalf("línea %d = %s %v, se esperaba debug op=%s ok=%v answer_id=a1", i, l.level, l.fields, ops[i], c.ok[i])
				}
				if d, ok := l.fields["duration_ms"].(int64); !ok || d < 0 {
					t.Fatalf("línea %d: duration_ms = %v (%T), se esperaba un entero >= 0", i, l.fields["duration_ms"], l.fields["duration_ms"])
				}
			}
		})
	}
}

// The verdict line of the list and criteria lanes carries the lane, the calls, the
// duration and the provider, which is named only if there was a call.
func TestPreserved_VerdictLineOfListAndCriteria(t *testing.T) {
	cases := []struct {
		name  string
		ans   m2m.PendingAnswer
		qtype string
		lane  ReviewLane
		calls int
	}{
		{"lista con dos pares", listAnswer("a1", "Venezuela, Quito y Bogotá"), llm.QuestionTypeShortAnswer, ReviewLaneList, 2},
		{"lista determinista", listAnswer("a1", "Ecuador Venezuela y Colombia"), llm.QuestionTypeShortAnswer, ReviewLaneList, 0},
		{"criterios", criteriaAnswer("a1", twoCriteriaPrep), llm.QuestionTypeOpenEnded, ReviewLaneCriteria, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, newFakeLearning(c.ans), newFakeModel(nil))
			process(t, r, reviewEvent(t, "attempt-1", c.qtype))
			lines := r.log.byMsg("answer revisada por LLM")
			if len(lines) != 1 {
				t.Fatalf("%d líneas del veredicto", len(lines))
			}
			f := lines[0].fields
			if f["lane"] != string(c.lane) || f["llm_calls"] != c.calls || len(r.model.ops()) != c.calls {
				t.Fatalf("campos %+v, llamadas al doble %d", f, len(r.model.ops()))
			}
			if d, ok := f["duration_ms"].(int64); !ok || d < 0 {
				t.Fatalf("duration_ms = %v (%T)", f["duration_ms"], f["duration_ms"])
			}
			prov, has := f["provider"]
			if (c.calls > 0 && prov != "fake") || (c.calls == 0 && has) {
				t.Fatalf("provider = %v (%v) con %d llamadas", prov, has, c.calls)
			}
		})
	}
}

// A list short answer with an item missing and no leftover candidate gets 0 points,
// without asking a pair.
func TestPreserved_ListMissingItemScoresZero(t *testing.T) {
	r := newRig(t, newFakeLearning(listAnswer("a1", "ecuador y colombia")), newFakeModel(nil))
	process(t, r, reviewEvent(t, "attempt-1", llm.QuestionTypeShortAnswer))
	assertCalls(t, r, 0)
	got, ok := r.learning.reviewed["a1"]
	if !ok || got.PointsAwarded != 0 {
		t.Fatalf("se escribe con 0 puntos: %+v (escrita=%v, marcas=%v)", got, ok, r.learning.marks)
	}
}

// reviewSpecOf reviews ans on the global lane and returns the answer_spec the prompt got.
func reviewSpecOf(t *testing.T, ans m2m.PendingAnswer, reply scriptedReply) *llm.AnswerSpec {
	t.Helper()
	prov := newCapturingProvider(map[string][]scriptedReply{"review_answer": {reply}})
	r := newRig(t, newFakeLearning(), newFakeModel(nil))
	ex := r.executor
	ex.Provider = prov
	if _, err := ReviewAnswerLane(context.Background(), r.eng, ex, ans, r.log); err != nil {
		t.Fatal(err)
	}
	if len(prov.calls) != 1 {
		t.Fatalf("%d llamadas", len(prov.calls))
	}
	var req llm.ReviewRequest
	if err := json.Unmarshal(prov.calls[0].Request, &req); err != nil {
		t.Fatal(err)
	}
	return req.AnswerSpec
}

// The answer_spec reaches only the short answer's prompt: an open answer with one does
// not carry it, and a blank alternative is dropped.
func TestPreserved_AnswerSpec(t *testing.T) {
	spec := json.RawMessage(`{"version":1,"alternatives":[{"text":"Lima"},{"text":"  "}],"rules":{"accents":false}}`)

	short := shortNoPrep("a1")
	short.AnswerSpec = spec
	got := reviewSpecOf(t, short, validShort)
	if got == nil || !slices.Equal(got.Alternatives, []string{"Lima"}) || got.Rules["accents"] {
		t.Fatalf("la corta lleva una alternativa (la en blanco cae) y accents=false: %+v", got)
	}

	open := openAnswer("a2")
	open.AnswerSpec = spec
	if got := reviewSpecOf(t, open, validOpen); got != nil {
		t.Fatalf("la abierta no lleva answer_spec: %+v", got)
	}
}
