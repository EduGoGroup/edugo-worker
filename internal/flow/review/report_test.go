package review

import (
	"context"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// The report carries cause_detail and derives the class from it; the text is capped.
func TestReport_CauseDetailAndCap(t *testing.T) {
	r := newRig(t, newFakeLearning(), newFakeModel(nil))
	r.flow.reportFailure(context.Background(), "attempt-1", flow.CauseTime, "check_criterion_time", strings.Repeat("ñ", 2000))
	r.flow.reportFailure(context.Background(), "attempt-1", flow.CauseService, "no_time_left", "")
	reps := r.reporter.all()
	if len(reps) != 2 {
		t.Fatalf("%d avisos", len(reps))
	}
	if reps[0].CauseClass != m2m.RescueCauseData || reps[0].CauseDetail != "time" || len(reps[0].Error) > m2m.MaxReportErrorBytes {
		t.Fatalf("aviso 1 %+v (len %d)", reps[0].CauseClass, len(reps[0].Error))
	}
	if !strings.HasPrefix(reps[0].Error, "check_criterion_time: ") {
		t.Fatalf("el motivo va delante: %.40q", reps[0].Error)
	}
	if reps[1].CauseClass != m2m.RescueCauseService || reps[1].CauseDetail != "service" || reps[1].Error != "no_time_left" {
		t.Fatalf("aviso 2 %+v", reps[1])
	}
	if len(r.log.byMsg("aviso de fallo enviado a learning")) != 2 {
		t.Fatal("cada aviso deja su línea")
	}
}

func TestMarkCause(t *testing.T) {
	for reason, want := range map[string]flow.Cause{
		"review_answer_quality": flow.CauseQuality,
		"judge_pair_time":       flow.CauseTime,
		"write_review_data":     flow.CauseData,
		"rara":                  flow.CauseUnknown,
		"sin_causa_valida":      flow.CauseUnknown,
	} {
		if got := markCause(reason); got != want {
			t.Errorf("markCause(%q) = %q, se esperaba %q", reason, got, want)
		}
	}
}
