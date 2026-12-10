package schoolsettings

import (
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

func TestValueOr_KeyPresent(t *testing.T) {
	s := m2m.SchoolSettings{
		SchoolID: "school-1",
		Settings: []m2m.ResolvedSetting{
			{Key: KeyPipelineMode, Value: PipelineModeOn, Source: "school"},
		},
	}

	got := ValueOr(s, KeyPipelineMode, PipelineModeOff)
	if got != PipelineModeOn {
		t.Fatalf("ValueOr = %q, esperaba %q", got, PipelineModeOn)
	}
}

func TestValueOr_EmptyStringFallsBackToDefault(t *testing.T) {
	s := m2m.SchoolSettings{
		SchoolID: "school-1",
		Settings: []m2m.ResolvedSetting{
			{Key: KeyPipelineMode, Value: "", Source: "school"},
		},
	}

	got := ValueOr(s, KeyPipelineMode, PipelineModeOff)
	if got != PipelineModeOff {
		t.Fatalf("ValueOr con valor vacío = %q, esperaba fallback %q", got, PipelineModeOff)
	}
}

func TestValueOr_AbsentFallsBackToDefault(t *testing.T) {
	s := m2m.SchoolSettings{
		SchoolID: "school-1",
		Settings: []m2m.ResolvedSetting{
			{Key: "other.key", Value: "val", Source: "default"},
		},
	}

	got := ValueOr(s, KeyPipelineMode, PipelineModeOff)
	if got != PipelineModeOff {
		t.Fatalf("ValueOr con clave ausente = %q, esperaba fallback %q", got, PipelineModeOff)
	}
}

func TestPipelineModeConstants(t *testing.T) {
	if KeyPipelineMode != "llm.pipeline.mode" {
		t.Fatalf("KeyPipelineMode = %q, esperaba %q", KeyPipelineMode, "llm.pipeline.mode")
	}
	if PipelineModeOff != "off" {
		t.Fatalf("PipelineModeOff = %q, esperaba %q", PipelineModeOff, "off")
	}
	if PipelineModeOn != "on" {
		t.Fatalf("PipelineModeOn = %q, esperaba %q", PipelineModeOn, "on")
	}
}

// The review keys and values are learning's contract (llm.review.mode/flow).
func TestReviewKeysAndValues(t *testing.T) {
	for got, want := range map[string]string{
		KeyReviewMode: "llm.review.mode", KeyReviewFlow: "llm.review.flow",
		ReviewModeOff: "off", ReviewModeLocal: "local", ReviewModeAPI: "api",
		ReviewFlowTeacher: "teacher", ReviewFlowDirect: "direct",
	} {
		if got != want {
			t.Fatalf("constante = %q, esperaba %q", got, want)
		}
	}
}
