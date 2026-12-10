package prep

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/api"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// reportsText renders each report as kind:class:detail.
func reportsText(reps []m2m.FailureReportRequest) []string {
	out := make([]string, len(reps))
	for i, r := range reps {
		out[i] = r.Kind + ":" + r.CauseClass + ":" + r.CauseDetail
	}
	return out
}

// expect asserts the exact temperatures the model saw, the question's preparation
// status, its row in «lo fallado» and the reports, in order.
func expect(t *testing.T, r *rig, temps []string, status, row string, reports ...string) {
	t.Helper()
	if got := r.model.tempsText(); !slices.Equal(got, temps) {
		t.Errorf("llamadas al modelo %v, se esperaban %v", got, temps)
	}
	gotStatus, gotRow, reps, _ := r.learning.snapshot()
	if gotStatus != status {
		t.Errorf("estado de la preparación %q, se esperaba %q", gotStatus, status)
	}
	if gotRow != row {
		t.Errorf("fila de lo fallado %q, se esperaba %q", gotRow, row)
	}
	if got := reportsText(reps); !slices.Equal(got, reports) {
		t.Errorf("avisos %v, se esperaban %v", got, reports)
	}
}

// indexOf returns the position of an event, or -1.
func indexOf(events []string, want string) int {
	for i, e := range events {
		if e == want {
			return i
		}
	}
	return -1
}

// exhaustedCase runs a preparation whose model fails twice the same way and asserts
// the two calls (the provider's temperature, then 0.3), the report with its fine cause
// before the failed write, and no dead-letter (Process returns nil).
func exhaustedCase(t *testing.T, reply prepReply, detail string) {
	t.Helper()
	r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel(reply))
	process(t, r)
	expect(t, r, []string{"nil", "0.3"}, m2m.PrepStatusFailed, rowFailed, "failure:data:"+detail)
	_, _, reps, events := r.learning.snapshot()
	if want := "prepare_question_" + detail; len(reps) != 1 || !strings.HasPrefix(reps[0].Error, want) ||
		reps[0].TargetType != m2m.RescueTargetQuestion || reps[0].TargetID != "q-1" {
		t.Errorf("el aviso debe llevar el motivo %q y la pregunta: %+v", want, reps)
	}
	rep, mark := indexOf(events, "report:failure:data"), indexOf(events, "outcome:failed")
	if rep < 0 || mark < 0 || rep > mark {
		t.Errorf("primero el aviso y luego failed (menor 2): %v", events)
	}
	if len(r.learning.saved) != 0 {
		t.Errorf("una preparación fallida no se guarda: %+v", r.learning.saved)
	}
	if out := r.learning.outcomes; len(out) != 1 || out[0].SourceHash != "hash-1" {
		t.Errorf("failed se escribe con el hash leído: %+v", out)
	}
}

func TestPrepFlowA_BrokenJSONIsQuality(t *testing.T) {
	exhaustedCase(t, prepReply{err: errBrokenJSON}, "quality")
}

func TestPrepFlowB_InvalidArtifactIsQuality(t *testing.T) {
	exhaustedCase(t, prepReply{raw: invalidPrep}, "quality")
}

func TestPrepFlowC_BrokenThenValidIsSaved(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	r := newRig(t, l, newFakeModel(prepReply{err: errBrokenJSON}, prepReply{raw: validOpenPrep}))
	process(t, r)
	expect(t, r, []string{"nil", "0.3"}, m2m.PrepStatusReady, rowNone)
	if len(l.saved) != 1 || string(l.saved[0].LLMPrep) != validOpenPrep || l.saved[0].SourceHash != "hash-1" {
		t.Fatalf("se guarda el artefacto válido con el hash leído: %+v", l.saved)
	}
}

func TestPrepFlowD_CappedOutputIsQuality(t *testing.T) {
	exhaustedCase(t, prepReply{err: errCapped}, "quality")
}

func TestPrepFlowE_TimeoutTwiceFails(t *testing.T) {
	exhaustedCase(t, prepReply{err: errTimedOut}, "time")
}

func TestPrepFlowF_UnknownErrorFails(t *testing.T) {
	exhaustedCase(t, prepReply{err: errUntracked}, "unknown")
}

func TestPrepFlowG_ServiceParks(t *testing.T) {
	r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel(prepReply{err: errRefused}))
	process(t, r)
	expect(t, r, []string{"nil"}, "pending", rowRetrying, "failure:service:service")
	_, _, reps, events := r.learning.snapshot()
	if !strings.HasPrefix(reps[0].Error, "prepare_question_service") {
		t.Errorf("el aviso lleva el motivo del motor: %q", reps[0].Error)
	}
	if indexOf(events, "outcome:failed") >= 0 {
		t.Errorf("aparcar no cierra la pregunta: %v", events)
	}
	if len(r.log.byMsg(flow.LogFlowParked)) != 1 {
		t.Error("aparcar deja su línea")
	}
}

func TestPrepFlowH_FailedWriteDownKeepsTheRow(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.outcomeErr[m2m.PrepStatusFailed] = errLearning503
	r := newRig(t, l, newFakeModel(prepReply{err: errBrokenJSON}))
	process(t, r)
	// The data report already opened the row failed; the service report of the park
	// does not move it, so the question is pending but not orphaned.
	expect(t, r, []string{"nil", "0.3"}, "pending", rowFailed, "failure:data:quality", "failure:service:service")
}

func TestPrepFlowI_EditedMeanwhile(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.saveErr = fmt.Errorf("%w: hash viejo", m2m.ErrPrepHashConflict)
	r := newRig(t, l, newFakeModel(prepReply{raw: validOpenPrep}))
	process(t, r)
	expect(t, r, []string{"nil"}, "pending", rowNone)
	if len(l.outcomes) != 0 {
		t.Errorf("el 409 no escribe ningún desenlace: %+v", l.outcomes)
	}
}

func TestPrepFlowJ_AlreadyReady(t *testing.T) {
	src := pendingSource(llm.QuestionTypeOpenEnded)
	src.LLMPrepStatus = m2m.PrepStatusReady
	l := newFakeLearning(src)
	r := newRig(t, l, newFakeModel())
	process(t, r)
	expect(t, r, nil, m2m.PrepStatusReady, rowNone)
	if _, _, _, events := l.snapshot(); !reflect.DeepEqual(events, []string{"source"}) {
		t.Errorf("solo se lee la fuente: %v", events)
	}
}

func TestPrepFlowK_ReviewOff(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	r := newRig(t, l, newFakeModel(), withSettings(fakeSettings{mode: schoolsettings.ReviewModeOff}))
	process(t, r)
	expect(t, r, nil, m2m.PrepStatusNone, rowNone, "not_applicable::")
	if len(l.outcomes) != 1 || l.outcomes[0].SourceHash != "hash-1" {
		t.Errorf("none se escribe con el hash leído: %+v", l.outcomes)
	}
	_, _, reps, _ := l.snapshot()
	if reps[0].TargetType != m2m.RescueTargetQuestion || reps[0].TargetID != "q-1" {
		t.Errorf("el «no aplica» va sobre la pregunta: %+v", reps[0])
	}
}

// The AI off acks even if the «no aplica» report is lost: none is already written.
func TestFlow_ReviewOff_ReportLostStillAcks(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.reportErr = errLearning503
	r := newRig(t, l, newFakeModel(), withSettings(fakeSettings{mode: schoolsettings.ReviewModeOff}))
	process(t, r)
	expect(t, r, nil, m2m.PrepStatusNone, rowNone)
	if _, _, _, events := l.snapshot(); indexOf(events, "outcome:none") > indexOf(events, "report:not_applicable:") {
		t.Errorf("antes del aviso se escribe none: %v", events)
	}
	if len(r.log.byMsg(processor.NotApplicableReportFailedLogMessage)) != 1 {
		t.Error("el «no aplica» perdido deja su línea")
	}
}

// Without a mode the platform default is off: same ending as K.
func TestFlow_DefaultModeIsOff(t *testing.T) {
	r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel(), withSettings(fakeSettings{}))
	process(t, r)
	expect(t, r, nil, m2m.PrepStatusNone, rowNone, "not_applicable::")
}

// The none write is outside the engine; if learning is down it parks instead of
// returning an error (with the transport lane an error would dead-letter the message).
func TestFlow_ReviewOff_NoneWriteDownParks(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.outcomeErr[m2m.PrepStatusNone] = errLearning503
	r := newRig(t, l, newFakeModel(), withSettings(fakeSettings{mode: schoolsettings.ReviewModeOff}))
	process(t, r)
	expect(t, r, nil, "pending", rowRetrying, "failure:service:service")
	if _, _, reps, _ := l.snapshot(); len(reps) != 1 || !strings.HasPrefix(reps[0].Error, reasonNoneService) {
		t.Errorf("el aviso debe llevar el motivo %q: %+v", reasonNoneService, reps)
	}
}

// If learning rejects the none write (a 4xx), the preparation closes failed with its
// own reason: first the report, then the failed write.
func TestFlow_ReviewOff_NoneWriteRejectedFails(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.outcomeErr[m2m.PrepStatusNone] = errLearning422
	r := newRig(t, l, newFakeModel(), withSettings(fakeSettings{mode: schoolsettings.ReviewModeOff}))
	process(t, r)
	expect(t, r, nil, m2m.PrepStatusFailed, rowFailed, "failure:data:data")
	if _, _, reps, _ := l.snapshot(); len(reps) != 1 || !strings.HasPrefix(reps[0].Error, reasonNoneRejected) {
		t.Errorf("el aviso debe llevar el motivo %q: %+v", reasonNoneRejected, reps)
	}
}

// An artifact that does not validate and then a valid one: the second is saved (the
// invalid one never is), with the retry at 0.3 and no report.
func TestFlow_InvalidThenValidIsSaved(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	r := newRig(t, l, newFakeModel(prepReply{raw: invalidPrep}, prepReply{raw: validOpenPrep}))
	process(t, r)
	expect(t, r, []string{"nil", "0.3"}, m2m.PrepStatusReady, rowNone)
	if len(l.saved) != 1 || string(l.saved[0].LLMPrep) != validOpenPrep || len(l.outcomes) != 0 {
		t.Fatalf("solo se guarda el artefacto válido: guardados %+v, cierres %+v", l.saved, l.outcomes)
	}
}

func TestFlow_SourceGoneEndsWithoutWork(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.sourceErr = errLearning404
	r := newRig(t, l, newFakeModel())
	process(t, r)
	expect(t, r, nil, "pending", rowNone)
	if _, _, _, events := l.snapshot(); !reflect.DeepEqual(events, []string{"source"}) {
		t.Errorf("una pregunta borrada no escribe nada: %v", events)
	}
	if len(r.log.byMsg(logFlowFailed)) != 0 || len(r.log.byMsg("la pregunta ya no existe, la preparación termina sin trabajo (ACK)")) != 1 {
		t.Error("una pregunta borrada no es un flujo fallido: termina sin trabajo")
	}
}

// Another 4xx of the source fails the flow; without source there is no hash, so
// nothing is written in learning (the table of the ficha).
func TestFlow_SourceRejectedWritesNothing(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.sourceErr = errLearning422
	r := newRig(t, l, newFakeModel())
	process(t, r)
	expect(t, r, nil, "pending", rowNone)
	if _, _, _, events := l.snapshot(); !reflect.DeepEqual(events, []string{"source"}) {
		t.Errorf("sin fuente no se escribe nada: %v", events)
	}
	lines := r.log.byMsg(logFlowFailed)
	if len(lines) != 1 || lines[0].fields["reason"] != "get_source_rejected_data" {
		t.Errorf("el fallo queda en el log con su motivo: %+v", lines)
	}
}

func TestFlow_SourceDownParks(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.sourceErr = errLearning503
	r := newRig(t, l, newFakeModel())
	process(t, r)
	expect(t, r, nil, "pending", rowRetrying, "failure:service:service")
}

func TestFlow_SettingsEdges(t *testing.T) {
	t.Run("4xx fails the flow", func(t *testing.T) {
		r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel(),
			withSettings(fakeSettings{err: errLearning422}))
		process(t, r)
		expect(t, r, nil, m2m.PrepStatusFailed, rowFailed, "failure:data:data")
	})
	t.Run("5xx parks", func(t *testing.T) {
		r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel(),
			withSettings(fakeSettings{err: errLearning503}))
		process(t, r)
		expect(t, r, nil, "pending", rowRetrying, "failure:service:service")
	})
}

func TestFlow_ModeWithoutProviderFails(t *testing.T) {
	r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel(),
		withSettings(fakeSettings{mode: schoolsettings.ReviewModeAPI}))
	process(t, r)
	expect(t, r, nil, m2m.PrepStatusFailed, rowFailed, "failure:data:data")
	if _, _, reps, _ := r.learning.snapshot(); !strings.HasPrefix(reps[0].Error, reasonNoProvider) {
		t.Errorf("motivo %q", reps[0].Error)
	}
}

func TestFlow_UnsupportedTypeFails(t *testing.T) {
	r := newRig(t, newFakeLearning(pendingSource("multiple_choice")), newFakeModel())
	process(t, r)
	expect(t, r, nil, m2m.PrepStatusFailed, rowFailed, "failure:data:data")
	if _, _, reps, _ := r.learning.snapshot(); !strings.HasPrefix(reps[0].Error, reasonUnsupportedType) {
		t.Errorf("motivo %q", reps[0].Error)
	}
}

func TestFlow_HappyPath(t *testing.T) {
	for _, tc := range []struct {
		name     string
		feedback *string
		consumed bool
	}{
		{"sin comentario", nil, false},
		{"comentario en blanco", strPtr("   "), false},
		{"con comentario", strPtr("faltó un criterio"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := pendingSource(llm.QuestionTypeShortAnswer)
			src.CorrectAnswer = strPtr("Lima")
			src.LLMPrepFeedback = tc.feedback
			l := newFakeLearning(src)
			m := newFakeModel(prepReply{raw: validShortPrep})
			r := newRig(t, l, m)
			process(t, r)
			expect(t, r, []string{"nil"}, m2m.PrepStatusReady, rowNone)
			if len(l.saved) != 1 || l.saved[0].ConsumedFeedback != tc.consumed || l.saved[0].SourceHash != "hash-1" {
				t.Fatalf("guardado %+v", l.saved)
			}
			if got := m.reqs[0]; got.QuestionType != llm.QuestionTypeShortAnswer || got.CorrectAnswer != "Lima" || got.Language != "es" {
				t.Errorf("petición %+v", got)
			}
			lines := r.log.byMsg("pregunta preparada por LLM")
			if len(lines) != 1 || lines[0].fields["question_id"] != "q-1" || lines[0].fields["consumed_feedback"] != tc.consumed {
				t.Errorf("línea del cierre: %+v", lines)
			}
		})
	}
}

// A pending or a failed question runs even if its hash did not change (HU-IA.4).
func TestFlow_FailedRunsAgain(t *testing.T) {
	src := pendingSource(llm.QuestionTypeOpenEnded)
	src.LLMPrepStatus = m2m.PrepStatusFailed
	r := newRig(t, newFakeLearning(src), newFakeModel(prepReply{raw: validOpenPrep}))
	process(t, r)
	expect(t, r, []string{"nil"}, m2m.PrepStatusReady, rowNone)
}

func TestFlow_SaveEdges(t *testing.T) {
	t.Run("4xx fails the flow", func(t *testing.T) {
		l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
		l.saveErr = errLearning422
		r := newRig(t, l, newFakeModel(prepReply{raw: validOpenPrep}))
		process(t, r)
		expect(t, r, []string{"nil"}, m2m.PrepStatusFailed, rowFailed, "failure:data:data")
	})
	t.Run("5xx parks", func(t *testing.T) {
		l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
		l.saveErr = errLearning503
		r := newRig(t, l, newFakeModel(prepReply{raw: validOpenPrep}))
		process(t, r)
		expect(t, r, []string{"nil"}, "pending", rowRetrying, "failure:service:service")
	})
}

// If the report does not get through, the question is not closed: failed without a row
// would be invisible in «lo fallado» (minor 2). It stays pending and orphaned, and the
// sweep republishes it.
func TestFlow_ReportLostDoesNotMarkFailed(t *testing.T) {
	for name, err := range map[string]error{"5xx": errLearning503, "4xx": errLearning422} {
		t.Run(name, func(t *testing.T) {
			l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
			l.reportErr = err
			r := newRig(t, l, newFakeModel(prepReply{raw: invalidPrep}))
			process(t, r)
			expect(t, r, []string{"nil", "0.3"}, "pending", rowNone)
			if _, _, _, events := l.snapshot(); indexOf(events, "outcome:failed") >= 0 {
				t.Errorf("sin aviso no se escribe failed: %v", events)
			}
		})
	}
}

// A 4xx of the failed write is logged: the row is already failed.
func TestFlow_FailedWriteRejectedIsLogged(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	l.outcomeErr[m2m.PrepStatusFailed] = errLearning422
	r := newRig(t, l, newFakeModel(prepReply{raw: invalidPrep}))
	process(t, r)
	expect(t, r, []string{"nil", "0.3"}, "pending", rowFailed, "failure:data:quality")
	if len(r.log.byMsg("no se pudo marcar failed la preparación (queda pending)")) != 1 {
		t.Error("el 4xx de failed deja su línea")
	}
}

// The api mode picks its own executor and translator: a 4xx of the paid provider is
// data and fails at the first call.
func TestFlow_APIModeSelectsItsExecutor(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	local := newFakeModel(prepReply{raw: validOpenPrep})
	paid := newFakeModel(prepReply{err: &api.StatusError{Code: 400, Msg: "llm api status 400"}})
	f, err := New(Config{
		Engine: newTestEngine(t), Settings: fakeSettings{mode: schoolsettings.ReviewModeAPI}, Learning: l, Reporter: l,
		Executors: map[string]Executor{
			schoolsettings.ReviewModeLocal: {Provider: local, Cause: api.NewTranslator()},
			schoolsettings.ReviewModeAPI:   {Provider: paid, Cause: api.NewTranslator()},
		},
		Logger: newRecLog(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Process(context.Background(), prepEvent(t, "q-1")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got := paid.tempsText(); !reflect.DeepEqual(got, []string{"nil"}) || len(local.tempsText()) != 0 {
		t.Fatalf("llamadas: api %v, local %v", got, local.tempsText())
	}
	status, row, reps, _ := l.snapshot()
	if status != m2m.PrepStatusFailed || row != rowFailed || !reflect.DeepEqual(reportsText(reps), []string{"failure:data:data"}) ||
		!strings.HasPrefix(reps[0].Error, "prepare_question_data") {
		t.Fatalf("estado %q, fila %q, avisos %+v", status, row, reps)
	}
}

// Shutdown: the message's context is cancelled, the flow parks without spending a call
// and the report still goes out with its own context.
func TestFlow_ShutdownParksWithoutSpending(t *testing.T) {
	r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.flow.Process(ctx, prepEvent(t, "q-1")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	expect(t, r, nil, "pending", rowRetrying, "failure:service:service")
	if _, _, reps, _ := r.learning.snapshot(); !strings.HasPrefix(reps[0].Error, string(flow.ReasonShutdown)) {
		t.Errorf("motivo %q", reps[0].Error)
	}
}

func TestFlow_MalformedEvent(t *testing.T) {
	r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel())
	bodies := map[string][]byte{
		"json roto":          []byte(`{no es json`),
		"otro event_type":    []byte(`{"event_type":"otro","payload":{"question_id":"q-1","assessment_id":"a-1"}}`),
		"sin question_id":    prepEvent(t, ""),
		"sin assessment_id":  []byte(`{"event_type":"question.prep_requested","payload":{"question_id":"q-1"}}`),
		"payload de otro ti": []byte(`{"event_type":"question.prep_requested","payload":"x"}`),
	}
	for name, body := range bodies {
		err := r.flow.Process(context.Background(), body)
		if !errors.Is(err, ErrMalformedPrepEvent) || !errors.Is(err, processor.ErrMalformedEvent) {
			t.Errorf("%s: se esperaba ErrMalformedPrepEvent (y ErrMalformedEvent), salió %v", name, err)
		}
		if !processor.IsPermanent(err) {
			t.Errorf("%s: el evento ilegible es permanente", name)
		}
	}
	if _, _, _, events := r.learning.snapshot(); len(events) != 0 {
		t.Errorf("un evento ilegible no toca learning: %v", events)
	}
}

func TestFlow_EventType(t *testing.T) {
	r := newRig(t, newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded)), newFakeModel())
	if r.flow.EventType() != "question.prep_requested" {
		t.Fatalf("EventType %q", r.flow.EventType())
	}
}

func TestNew_Validates(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	ok := Config{Engine: newTestEngine(t), Settings: fakeSettings{}, Learning: l, Logger: newRecLog()}
	if _, err := New(ok); err != nil {
		t.Fatalf("la configuración mínima vale (sin avisos ni ejecutores): %v", err)
	}
	for name, mutate := range map[string]func(*Config){
		"sin motor":    func(c *Config) { c.Engine = nil },
		"sin settings": func(c *Config) { c.Settings = nil },
		"sin learning": func(c *Config) { c.Learning = nil },
		"sin logger":   func(c *Config) { c.Logger = nil },
	} {
		cfg := ok
		mutate(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: se esperaba error", name)
		}
	}
}

// Without a reporter the flow still closes the question: the failed write does not
// depend on a row nobody can write.
func TestFlow_NoReporterStillMarksFailed(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	f, err := New(Config{
		Engine: newTestEngine(t), Settings: fakeSettings{mode: schoolsettings.ReviewModeLocal}, Learning: l,
		Executors: map[string]Executor{schoolsettings.ReviewModeLocal: {Provider: newFakeModel(prepReply{raw: invalidPrep}), Cause: api.NewTranslator()}},
		Logger:    newRecLog(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Process(context.Background(), prepEvent(t, "q-1")); err != nil {
		t.Fatal(err)
	}
	if status, _, reps, _ := l.snapshot(); status != m2m.PrepStatusFailed || len(reps) != 0 {
		t.Fatalf("estado %q, avisos %v", status, reps)
	}
}
