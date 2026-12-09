package material

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

func TestFlow_UnreadablePDFFails(t *testing.T) {
	cases := []struct {
		name       string
		dlErr      error
		extractErr error
		text       string
	}{
		{name: "ErrPDFCorrupt", extractErr: pdf.ErrPDFCorrupt},
		{name: "ErrPDFScanned", extractErr: pdf.ErrPDFScanned},
		{name: "ErrPDFEmpty", extractErr: pdf.ErrPDFEmpty},
		{name: "ErrPDFTooLarge", extractErr: pdf.ErrPDFTooLarge},
		{name: "m2m.ErrFileTooLarge", dlErr: m2m.ErrFileTooLarge},
		{name: "0 chunks from whitespace", text: "   \n\t  "},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			if tc.dlErr != nil {
				h.dl.err = tc.dlErr
			}
			if tc.extractErr != nil {
				h.extract.err = tc.extractErr
			}
			if tc.text != "" {
				h.extract.result = &pdf.ExtractionResult{Text: tc.text}
			}

			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("PDF ilegible debe fallar el job y devolver nil: %v", err)
			}
			if len(h.store.failCalls) != 1 {
				t.Fatalf("debía llamar FailJob una vez, got %d", len(h.store.failCalls))
			}
			fc := h.store.failCalls[0]
			if fc.phase != 0 {
				t.Fatalf("phase = %d, quiero 0", fc.phase)
			}
			if fc.reasonCode == nil || *fc.reasonCode != "pdf_unreadable_data" {
				t.Fatalf("reason_code = %v, quiero pdf_unreadable_data", fc.reasonCode)
			}
			if !strings.HasPrefix(fc.lastError, jobReasonUnreadablePDF) {
				t.Fatalf("last_error = %q, debe iniciar con %q", fc.lastError, jobReasonUnreadablePDF)
			}
		})
	}
}

func TestFlow_DownloadTimeoutFailsAfterTwo(t *testing.T) {
	h := newTestHarness(t)
	h.dl.err = fmt.Errorf("download request failed: %w", context.DeadlineExceeded)

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("timeout de descarga agotado debe fallar el job y devolver nil: %v", err)
	}
	if h.dl.callCount() != 2 {
		t.Fatalf("fetch_pdf tiene attempts=2: llamadas = %d", h.dl.callCount())
	}
	if len(h.store.failCalls) != 1 {
		t.Fatalf("debía llamar FailJob una vez, got %d", len(h.store.failCalls))
	}
	fc := h.store.failCalls[0]
	if fc.reasonCode == nil || *fc.reasonCode != "pdf_unreadable_time" {
		t.Fatalf("reason_code = %v, quiero pdf_unreadable_time", fc.reasonCode)
	}
	if !strings.HasPrefix(fc.lastError, jobReasonUnreadablePDF) {
		t.Fatalf("last_error = %q, debe iniciar con %q", fc.lastError, jobReasonUnreadablePDF)
	}
}

func TestFlow_StorageDownParks(t *testing.T) {
	h := newTestHarness(t)
	h.dl.err = fmt.Errorf("download returned status 503: storage unavailable")

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("storage caído debe aparcar y devolver nil: %v", err)
	}
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].reasonCode != "fetch_pdf_service" {
		t.Fatalf("debía aparcar con fetch_pdf_service: %+v", h.store.parkCalls)
	}
	if len(h.store.failCalls) != 0 {
		t.Fatalf("no debía llamar FailJob al aparcar: %+v", h.store.failCalls)
	}
}

func TestFlow_PipelineOffClosesFromPending(t *testing.T) {
	cases := []struct {
		name     string
		settings []m2m.ResolvedSetting
		failErr  error
	}{
		{
			name:     "mode off",
			settings: []m2m.ResolvedSetting{{Key: schoolsettings.KeyPipelineMode, Value: schoolsettings.PipelineModeOff}},
		},
		{
			name:     "mode absent",
			settings: nil,
		},
		{
			name:     "409 en FailJob se ignora",
			settings: []m2m.ResolvedSetting{{Key: schoolsettings.KeyPipelineMode, Value: schoolsettings.PipelineModeOff}},
			failErr:  m2m.ErrPipelineConflict,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			h.settings.settings = m2m.SchoolSettings{SchoolID: "school-1", Settings: tc.settings}
			h.store.failErr = tc.failErr

			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("pipeline off debe devolver nil: %v", err)
			}
			if h.store.getJobCalls != 0 || len(h.store.updateCalls) != 0 {
				t.Fatalf("bug 0159: no debe llamar GetJob ni take_job (get=%d, upd=%d)", h.store.getJobCalls, len(h.store.updateCalls))
			}
			if len(h.store.failCalls) != 1 {
				t.Fatalf("debía llamar FailJob una vez, got %d", len(h.store.failCalls))
			}
			fc := h.store.failCalls[0]
			if fc.phase != 0 || fc.lastError != jobReasonPipelineOff {
				t.Fatalf("FailJob inesperado: phase=%d lastError=%q (quiero %q)", fc.phase, fc.lastError, jobReasonPipelineOff)
			}
		})
	}
}

func TestFlow_SettingsDownParksFromPending(t *testing.T) {
	h := newTestHarness(t)
	h.settings.err = fmt.Errorf("settings request failed: %w", syscall.ECONNREFUSED)

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("settings caído debe aparcar y devolver nil: %v", err)
	}
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 0 || h.store.parkCalls[0].reasonCode != "school_settings_service" {
		t.Fatalf("debía aparcar desde pending (phase 0) con school_settings_service: %+v", h.store.parkCalls)
	}
	if h.store.getJobCalls != 0 || len(h.store.updateCalls) != 0 {
		t.Fatalf("no debe llamar GetJob ni take_job si falla settings")
	}
}

func TestFlow_SettingsRejectedFails(t *testing.T) {
	h := newTestHarness(t)
	h.settings.err = fmt.Errorf("%w: returned status 400: invalid school", m2m.ErrLearningPermanent)

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("settings 4xx debe fallar desde pending y devolver nil: %v", err)
	}
	if h.store.getJobCalls != 0 || len(h.store.updateCalls) != 0 {
		t.Fatalf("no debe llamar GetJob ni take_job si settings 4xx")
	}
	if len(h.store.failCalls) != 1 {
		t.Fatalf("debía llamar FailJob una vez, got %d", len(h.store.failCalls))
	}
	fc := h.store.failCalls[0]
	if fc.phase != 0 || fc.reasonCode == nil || *fc.reasonCode != "settings_rejected_data" {
		t.Fatalf("FailJob inesperado: %+v", fc)
	}
	if !strings.HasPrefix(fc.lastError, jobReasonPermanent) {
		t.Fatalf("last_error = %q, debe iniciar con %q", fc.lastError, jobReasonPermanent)
	}
}
