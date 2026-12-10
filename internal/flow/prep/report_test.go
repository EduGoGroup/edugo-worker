package prep

import (
	"context"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// The report carries cause_detail and derives the class from it; the reason goes first
// in last_error and the text is capped.
func TestReport_CauseDetailAndReason(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	r := newRig(t, l, newFakeModel())
	for _, c := range []struct {
		detail flow.Cause
		reason flow.Reason
		msg    string
	}{
		{flow.CauseQuality, "prepare_question_quality", strings.Repeat("ñ", 2000)},
		{flow.CauseTime, "prepare_question_time", "plazo"},
		{flow.CauseUnknown, "prepare_question_unknown", "raro"},
		{flow.CauseData, "save_prep_rejected_data", "422"},
		{flow.CauseService, "no_time_left", ""},
	} {
		if _, err := r.flow.sendReport(context.Background(), "q-1", c.detail, c.reason, c.msg); err != nil {
			t.Fatal(err)
		}
	}
	_, _, reps, _ := l.snapshot()
	if len(reps) != 5 {
		t.Fatalf("%d avisos", len(reps))
	}
	for i, want := range []struct{ class, detail string }{
		{m2m.RescueCauseData, "quality"}, {m2m.RescueCauseData, "time"}, {m2m.RescueCauseData, "unknown"},
		{m2m.RescueCauseData, "data"}, {m2m.RescueCauseService, "service"},
	} {
		rep := reps[i]
		if rep.CauseClass != want.class || rep.CauseDetail != want.detail || rep.Kind != m2m.RescueKindFailure ||
			rep.TargetType != m2m.RescueTargetQuestion || rep.TargetID != "q-1" {
			t.Errorf("aviso %d: %+v", i, rep)
		}
	}
	if !strings.HasPrefix(reps[0].Error, "prepare_question_quality: ") || len(reps[0].Error) > m2m.MaxReportErrorBytes {
		t.Errorf("el motivo va delante y el texto se recorta: %.40q (len %d)", reps[0].Error, len(reps[0].Error))
	}
	if reps[4].Error != "no_time_left" {
		t.Errorf("sin mensaje, solo el motivo: %q", reps[4].Error)
	}
}

// The park report is best-effort and leaves its line, sent or lost.
func TestReport_ParkLines(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	r := newRig(t, l, newFakeModel())
	r.flow.reportParked(context.Background(), "q-1", "prepare_question_service", "caído")
	lines := r.log.byMsg(processor.FailureReportedLogMessage)
	if len(lines) != 1 || lines[0].fields["cause_detail"] != "service" || lines[0].fields["target_id"] != "q-1" ||
		lines[0].fields["reason"] != "prepare_question_service" {
		t.Fatalf("línea del aviso: %+v", lines)
	}
	l.reportErr = errLearning503
	r.flow.reportParked(context.Background(), "q-1", "prepare_question_service", "caído")
	if len(r.log.byMsg(processor.FailureReportFailedLogMessage)) != 1 {
		t.Fatal("un aviso perdido deja su línea")
	}
}

// «No aplica» goes over the question; without a reporter nothing is sent.
func TestReport_Off(t *testing.T) {
	l := newFakeLearning(pendingSource(llm.QuestionTypeOpenEnded))
	r := newRig(t, l, newFakeModel())
	r.flow.reportOff(context.Background(), "q-1")
	_, _, reps, _ := l.snapshot()
	if len(reps) != 1 || reps[0].Kind != m2m.RescueKindNotApplicable || reps[0].TargetType != m2m.RescueTargetQuestion ||
		reps[0].CauseClass != "" || reps[0].CauseDetail != "" {
		t.Fatalf("avisos %+v", reps)
	}
	if len(r.log.byMsg(processor.NotApplicableReportedLogMessage)) != 1 {
		t.Fatal("el «no aplica» deja su línea")
	}
}
