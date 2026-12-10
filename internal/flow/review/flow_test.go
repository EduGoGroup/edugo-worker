package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// assertOneReport checks the single report of the execution (minor 3).
func assertOneReport(t *testing.T, r *rig, class, detail, reasonPrefix string) {
	t.Helper()
	reps := r.reporter.all()
	if len(reps) != 1 {
		t.Fatalf("se esperaba un solo aviso, hubo %d: %+v", len(reps), reps)
	}
	got := reps[0]
	if got.TargetType != m2m.RescueTargetAttempt || got.Kind != m2m.RescueKindFailure ||
		got.CauseClass != class || got.CauseDetail != detail || !strings.HasPrefix(got.Error, reasonPrefix) {
		t.Fatalf("aviso inesperado: %+v (se esperaba %s/%s/%s…)", got, class, detail, reasonPrefix)
	}
}

func assertNoReport(t *testing.T, r *rig) {
	t.Helper()
	if reps := r.reporter.all(); len(reps) != 0 {
		t.Fatalf("no se esperaba aviso, hubo %+v", reps)
	}
}

func assertCalls(t *testing.T, r *rig, want int) {
	t.Helper()
	if got := r.model.ops(); len(got) != want {
		t.Fatalf("se esperaban %d llamadas al modelo, hubo %d: %v", want, len(got), got)
	}
}

// caseA is the attempt of case A: three open answers, the 2nd answers {} always.
func caseA(t *testing.T) *rig {
	t.Helper()
	model := newFakeModel(nil)
	model.byText["respuesta a2"] = []scriptedReply{invalidVerdict}
	return newRig(t, newFakeLearning(openAnswer("a1"), openAnswer("a2"), openAnswer("a3")), model)
}

// Case A · global: an invalid verdict spends two tries, the answer is marked and the
// others go on. 4 calls: nil, nil, 0.3, nil.
func TestReviewFlowA_InvalidVerdictMarksAndOthersGoOn(t *testing.T) {
	r := caseA(t)
	process(t, r, reviewEvent(t, "attempt-1"))

	assertCalls(t, r, 4)
	if got, want := tempsText(r.model.temps()), []string{"nil", "nil", "0.3", "nil"}; !slices.Equal(got, want) {
		t.Fatalf("temperaturas %v, se esperaban %v", got, want)
	}
	if r.learning.writes != 2 || r.learning.marks["a2"] != "review_answer_quality" || len(r.learning.marks) != 1 {
		t.Fatalf("revisiones=%d marcas=%v", r.learning.writes, r.learning.marks)
	}
	if r.learning.finalizes != 0 || r.learning.releases != 1 {
		t.Fatalf("sin finalize y con el candado suelto: finalize=%d release=%d", r.learning.finalizes, r.learning.releases)
	}
	assertOneReport(t, r, m2m.RescueCauseData, "quality", "review_answer_quality")
	// The mark is written before the next answer starts.
	ev := r.learning.events
	if i, j := slices.Index(ev, "mark:a2"), slices.Index(ev, "write:a3"); i < 0 || j < 0 || i > j {
		t.Fatalf("la marca debe escribirse antes de la siguiente respuesta: %v", ev)
	}
}

// Case B · resume: the attempt of A, with the 2nd marked, makes no call and no write
// and reports the mark again.
func TestReviewFlowB_ResumeSkipsTheMarkedAnswer(t *testing.T) {
	r := caseA(t)
	process(t, r, reviewEvent(t, "attempt-1"))

	again := newRig(t, r.learning, newFakeModel(nil))
	writes, markWrites := r.learning.writes, r.learning.markWrites
	process(t, again, reviewEvent(t, "attempt-1"))

	assertCalls(t, again, 0)
	if r.learning.writes != writes || r.learning.markWrites != markWrites {
		t.Fatal("la reanudación no escribe nada")
	}
	assertOneReport(t, again, m2m.RescueCauseData, "quality", "review_answer_quality")
}

// caseE is the attempt of case E: three open answers, the 2nd refuses the connection.
func caseE(t *testing.T) *rig {
	t.Helper()
	model := newFakeModel(nil)
	model.byText["respuesta a2"] = []scriptedReply{{err: errRefused}}
	return newRig(t, newFakeLearning(openAnswer("a1"), openAnswer("a2"), openAnswer("a3")), model)
}

// Case E · service mid-attempt: the flow parks without spending the try; one review, no
// mark, service report.
func TestReviewFlowE_ServiceParksTheAttempt(t *testing.T) {
	r := caseE(t)
	process(t, r, reviewEvent(t, "attempt-1"))

	assertCalls(t, r, 2)
	if r.learning.writes != 1 || len(r.learning.marks) != 0 || r.learning.releases != 1 || r.learning.finalizes != 0 {
		t.Fatalf("revisiones=%d marcas=%v release=%d finalize=%d", r.learning.writes, r.learning.marks,
			r.learning.releases, r.learning.finalizes)
	}
	assertOneReport(t, r, m2m.RescueCauseService, "service", "review_answer_service")
}

// Case F · resume of E: the 2nd and the 3rd remain; the attempt completes, no report.
func TestReviewFlowF_ResumeOfServiceCompletes(t *testing.T) {
	r := caseE(t)
	process(t, r, reviewEvent(t, "attempt-1"))

	again := newRig(t, r.learning, newFakeModel(nil))
	process(t, again, reviewEvent(t, "attempt-1"))

	assertCalls(t, again, 2)
	if r.learning.writes != 3 || r.learning.finalizes != 1 {
		t.Fatalf("intento completo: revisiones=%d finalize=%d", r.learning.writes, r.learning.finalizes)
	}
	assertNoReport(t, again)
}

// Case I · the teacher first: the 1st write gets 409 ATTEMPT_ANSWER_NOT_REVIEWABLE; the
// child is done without writing and the 2nd is written, with no report.
func TestReviewFlowI_TeacherReviewedFirst(t *testing.T) {
	learning := newFakeLearning(openAnswer("a1"), openAnswer("a2"))
	learning.writeErr["a1"] = fmt.Errorf("%w: 409", m2m.ErrAnswerNotReviewable)
	r := newRig(t, learning, newFakeModel(nil))
	process(t, r, reviewEvent(t, "attempt-1"))

	assertCalls(t, r, 2)
	if _, ok := learning.reviewed["a2"]; !ok || len(learning.marks) != 0 {
		t.Fatalf("la 2.ª se escribe y nada se marca: %v %v", learning.reviewed, learning.marks)
	}
	assertNoReport(t, r)
}

// Case J · no time left: the clock does not let the 3rd start; service report with
// no_time_left and the 3rd without mark.
func TestReviewFlowJ_NoTimeLeftParks(t *testing.T) {
	model := newFakeModel(nil)
	r := newRig(t, newFakeLearning(openAnswer("a1"), openAnswer("a2"), openAnswer("a3")), model)
	model.onCall = func(string) { r.clock.Advance(4 * time.Minute) }
	process(t, r, reviewEvent(t, "attempt-1"))

	assertCalls(t, r, 2)
	if len(r.learning.marks) != 0 || r.learning.writes != 2 || r.learning.releases != 1 {
		t.Fatalf("revisiones=%d marcas=%v release=%d", r.learning.writes, r.learning.marks, r.learning.releases)
	}
	assertOneReport(t, r, m2m.RescueCauseService, "service", "no_time_left")
}

func TestFlow_EventType(t *testing.T) {
	r := newRig(t, newFakeLearning(), newFakeModel(nil))
	if r.flow.EventType() != processor.EventTypeAttemptReviewRequested {
		t.Fatalf("event_type %q", r.flow.EventType())
	}
}

// IA off (or no setting): ack without claim and a «no aplica» report.
func TestFlow_ReviewOff_NotApplicable(t *testing.T) {
	for name, s := range map[string]fakeSettings{
		"off":        {settings: settingsWith(schoolsettings.KeyReviewMode, schoolsettings.ReviewModeOff)},
		"sin ajuste": {settings: settingsWith()},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, newFakeLearning(openAnswer("a1")), newFakeModel(nil), withSettings(s))
			process(t, r, reviewEvent(t, "attempt-1"))
			reps := r.reporter.all()
			if r.learning.claims != 0 || len(reps) != 1 || reps[0].Kind != m2m.RescueKindNotApplicable {
				t.Fatalf("claims=%d avisos=%+v", r.learning.claims, reps)
			}
			if len(r.log.byMsg("review apagado para la escuela, se ignora (ACK)")) != 1 {
				t.Fatal("falta la línea de la IA apagada")
			}
		})
	}
}

// A malformed event is the only error: it wraps ErrMalformedEvent (permanent).
func TestFlow_MalformedEvent(t *testing.T) {
	r := newRig(t, newFakeLearning(), newFakeModel(nil))
	for _, payload := range [][]byte{[]byte("{"), []byte(`{"event_type":"attempt.review_requested","payload":{}}`)} {
		if err := r.flow.Process(context.Background(), payload); !errors.Is(err, processor.ErrMalformedEvent) {
			t.Fatalf("se esperaba ErrMalformedEvent, salió %v", err)
		}
	}
	assertNoReport(t, r)
}

// Both 409 of the lock: abstain without report, release or model call.
func TestFlow_ClaimConflict_Abstains(t *testing.T) {
	for _, code := range []string{claimConflictCodeActive, claimConflictCodeNotPending} {
		t.Run(code, func(t *testing.T) {
			learning := newFakeLearning(openAnswer("a1"))
			learning.claimErr = fmt.Errorf("%w: {\"code\":%q}", m2m.ErrClaimConflict, code)
			r := newRig(t, learning, newFakeModel(nil))
			process(t, r, reviewEvent(t, "attempt-1"))
			assertCalls(t, r, 0)
			assertNoReport(t, r)
			lines := r.log.byMsg("intento no reclamable, se abstiene (ACK)")
			if learning.releases != 0 || len(lines) != 1 || lines[0].fields["causa"] == "desconocida" {
				t.Fatalf("release=%d líneas=%+v", learning.releases, lines)
			}
		})
	}
}

// The learning edges before and after the lock: 4xx fails the flow (data), 5xx parks
// it (service); with the lock held it is released.
func TestFlow_LearningEdges(t *testing.T) {
	perm := fmt.Errorf("%w: status 400", m2m.ErrLearningPermanent)
	down := errors.New("claim returned status 503: x")
	cases := []struct {
		name    string
		set     func(*fakeLearning, *fakeSettings)
		class   string
		reason  string
		release int
	}{
		{"settings 4xx", func(_ *fakeLearning, s *fakeSettings) { s.err = perm }, m2m.RescueCauseData, "settings_rejected_data", 0},
		{"settings 5xx", func(_ *fakeLearning, s *fakeSettings) { s.err = down }, m2m.RescueCauseService, "settings_service", 0},
		{"claim 4xx", func(l *fakeLearning, _ *fakeSettings) { l.claimErr = perm }, m2m.RescueCauseData, "claim_rejected_data", 0},
		{"claim 5xx", func(l *fakeLearning, _ *fakeSettings) { l.claimErr = down }, m2m.RescueCauseService, "claim_service", 0},
		{"list 4xx", func(l *fakeLearning, _ *fakeSettings) { l.pendingErr = perm }, m2m.RescueCauseData, "list_pending_rejected_data", 1},
		{"finalize 4xx", func(l *fakeLearning, _ *fakeSettings) { l.finalizeErr = perm }, m2m.RescueCauseData, "finalize_rejected_data", 1},
		{"mark 4xx", func(l *fakeLearning, _ *fakeSettings) { l.markErr = perm }, m2m.RescueCauseData, "write_mark_rejected_data", 1},
		{"list 5xx", func(l *fakeLearning, _ *fakeSettings) { l.pendingErr = down }, m2m.RescueCauseService, "list_pending_service", 1},
		{"write 5xx", func(l *fakeLearning, _ *fakeSettings) { l.writeErr["a1"] = down }, m2m.RescueCauseService, "write_review_service", 1},
		{"finalize 5xx", func(l *fakeLearning, _ *fakeSettings) { l.finalizeErr = down }, m2m.RescueCauseService, "finalize_service", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			learning := newFakeLearning(openAnswer("a1"))
			model := newFakeModel(nil)
			if c.name == "mark 4xx" {
				model.script["review_answer"] = []scriptedReply{invalidVerdict}
			}
			settings := fakeSettings{settings: settingsWith(schoolsettings.KeyReviewMode, schoolsettings.ReviewModeLocal,
				schoolsettings.KeyReviewFlow, schoolsettings.ReviewFlowDirect)}
			c.set(learning, &settings)
			r := newRig(t, learning, model, withSettings(settings))
			process(t, r, reviewEvent(t, "attempt-1"))
			detail := "data"
			if c.class == m2m.RescueCauseService {
				detail = "service"
			}
			assertOneReport(t, r, c.class, detail, c.reason)
			if learning.releases != c.release {
				t.Fatalf("release=%d, se esperaba %d", learning.releases, c.release)
			}
		})
	}
}

// A mode without provider fails the flow without claiming (debt 190).
func TestFlow_ModeWithoutProvider(t *testing.T) {
	s := fakeSettings{settings: settingsWith(schoolsettings.KeyReviewMode, schoolsettings.ReviewModeAPI)}
	r := newRig(t, newFakeLearning(openAnswer("a1")), newFakeModel(nil), withSettings(s))
	process(t, r, reviewEvent(t, "attempt-1"))
	if r.learning.claims != 0 {
		t.Fatal("sin proveedor no se reclama")
	}
	assertOneReport(t, r, m2m.RescueCauseData, "data", reasonNoProvider)
}

// The closures without marks: direct finalizes; teacher, or any short answer, releases.
func TestFlow_ClosureWithoutMarks(t *testing.T) {
	cases := []struct {
		name       string
		reviewFlow string
		types      []string
		answers    []string
		finalizes  int
		releases   int
		line       string
	}{
		{"direct", schoolsettings.ReviewFlowDirect, nil, []string{"a1", "a2"}, 1, 0, "attempt finalizado (flow direct)"},
		{"teacher", schoolsettings.ReviewFlowTeacher, nil, []string{"a1"}, 0, 1,
			"review completada, flujo teacher/short_answer: release-claim (sin finalize)"},
		{"mixto", schoolsettings.ReviewFlowDirect, []string{"open_ended", "short_answer"}, []string{"a1"}, 0, 1,
			"review completada, flujo teacher/short_answer: release-claim (sin finalize)"},
		{"direct sin pendientes", schoolsettings.ReviewFlowDirect, nil, nil, 1, 0, "attempt finalizado (flow direct)"},
		{"teacher sin pendientes", schoolsettings.ReviewFlowTeacher, nil, nil, 0, 1,
			"review sin pendientes, flujo teacher/short_answer: release-claim"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			learning := newFakeLearning()
			for _, id := range c.answers {
				learning.answers = append(learning.answers, openAnswer(id))
			}
			r := newRig(t, learning, newFakeModel(nil), withReviewFlow(c.reviewFlow))
			process(t, r, reviewEvent(t, "attempt-1", c.types...))
			if learning.finalizes != c.finalizes || learning.releases != c.releases || len(r.log.byMsg(c.line)) != 1 {
				t.Fatalf("finalize=%d release=%d (se esperaban %d/%d) línea %q=%d", learning.finalizes,
					learning.releases, c.finalizes, c.releases, c.line, len(r.log.byMsg(c.line)))
			}
			if learning.writes != len(c.answers) || len(r.log.byMsg("answer revisada por LLM")) != len(c.answers) {
				t.Fatalf("revisiones=%d", learning.writes)
			}
			assertNoReport(t, r)
		})
	}
}

// The record step runs for every child but writes only for the ones that go to the
// teacher: a done child writes no mark.
func TestFlow_DoneChildWritesNoMark(t *testing.T) {
	r := newRig(t, newFakeLearning(openAnswer("a1"), openAnswer("a2")), newFakeModel(nil))
	process(t, r, reviewEvent(t, "attempt-1"))
	for _, e := range r.learning.events {
		if strings.HasPrefix(e, "mark:") {
			t.Fatalf("un hijo hecho no escribe marca: %v", r.learning.events)
		}
	}
}

// Shutdown mid-review parks without spending the try: service report, lock released,
// nothing marked.
func TestFlow_ShutdownParksWithoutSpending(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	model := newFakeModel(nil)
	model.onCall = func(string) { cancel() }
	r := newRig(t, newFakeLearning(openAnswer("a1"), openAnswer("a2")), model)
	if err := r.flow.Process(ctx, reviewEvent(t, "attempt-1")); err != nil {
		t.Fatalf("el apagado confirma: %v", err)
	}
	assertCalls(t, r, 1)
	if len(r.learning.marks) != 0 || r.learning.writes != 0 || r.learning.releases != 1 {
		t.Fatalf("marcas=%v revisiones=%d release=%d", r.learning.marks, r.learning.writes, r.learning.releases)
	}
	assertOneReport(t, r, m2m.RescueCauseService, "service", "shutdown")
}

// With the enmienda of 2026-12-07: the flow holds its host's turn, the model load comes
// before claim, and the first call does not wait for a turn.
func TestFlow_HoldsItsHostTurnAndPreloads(t *testing.T) {
	limiter := inferencecap.New("local", 1, nil)
	learning := newFakeLearning(openAnswer("a1"))
	model := newFakeModel(nil)
	model.turn = limiter
	var waited error
	r := newRig(t, learning, model, withExecutor(func(ex *Executor) {
		ex.Turns = limiter
		ex.Preload = func(ctx context.Context) error {
			learning.mu.Lock()
			learning.event("preload")
			learning.mu.Unlock()
			release, err := limiter.Acquire(ctx)
			if err != nil {
				waited = err
				return err
			}
			release()
			return nil
		}
	}))
	process(t, r, reviewEvent(t, "attempt-1"))

	if waited != nil || model.turnErr != nil {
		t.Fatalf("con el turno retenido ni la carga ni la llamada esperan: %v %v", waited, model.turnErr)
	}
	assertCalls(t, r, 1)
	if i, j := slices.Index(learning.events, "preload"), slices.Index(learning.events, "claim"); i < 0 || j < 0 || i > j {
		t.Fatalf("la carga llega antes que claim: %v", learning.events)
	}
	if len(r.log.byMsg("turno de inferencia tomado")) != 1 || len(r.log.byMsg("turno de inferencia soltado")) != 1 {
		t.Fatal("faltan las líneas del turno")
	}
	// The turn is free again after the message.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := limiter.Acquire(ctx)
	if err != nil {
		t.Fatalf("el turno debe quedar libre: %v", err)
	}
	release()
}

// Cancelled while waiting for the turn: no claim, service report (shutdown).
func TestFlow_CancelledWhileWaitingForTurn(t *testing.T) {
	limiter, changes := watchedLimiter()
	busy, err := limiter.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer busy()
	learning := newFakeLearning(openAnswer("a1"))
	r := newRig(t, learning, newFakeModel(nil), withExecutor(func(ex *Executor) { ex.Turns = limiter }))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.flow.Process(ctx, reviewEvent(t, "attempt-1")) }()
	waitTurnQueue(t, changes, 1)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("confirma: %v", err)
	}
	if learning.claims != 0 {
		t.Fatal("sin turno no se reclama")
	}
	assertOneReport(t, r, m2m.RescueCauseService, "service", "shutdown")
}
