package material

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

type logEntry struct {
	level  string
	msg    string
	fields []any
}

type testLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

func (l *testLogger) record(level, msg string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, logEntry{level: level, msg: msg, fields: fields})
}
func (l *testLogger) Debug(msg string, kvs ...any) { l.record("debug", msg, kvs...) }
func (l *testLogger) Info(msg string, kvs ...any)  { l.record("info", msg, kvs...) }
func (l *testLogger) Warn(msg string, kvs ...any)  { l.record("warn", msg, kvs...) }
func (l *testLogger) Error(msg string, kvs ...any) { l.record("error", msg, kvs...) }
func (l *testLogger) Fatal(msg string, kvs ...any) { l.record("fatal", msg, kvs...) }
func (l *testLogger) Sync() error                  { return nil }
func (l *testLogger) With(...any) logger.Logger    { return l }
func (l *testLogger) countMsg(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.entries {
		if e.msg == msg {
			n++
		}
	}
	return n
}

type fakeSettings struct {
	mu       sync.Mutex
	calls    int
	settings m2m.SchoolSettings
	err      error
}

func (s *fakeSettings) GetSettings(_ context.Context, schoolID string) (m2m.SchoolSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.settings.SchoolID != "" && schoolID != s.settings.SchoolID {
		return m2m.SchoolSettings{}, fmt.Errorf("unexpected schoolID %q, want %q", schoolID, s.settings.SchoolID)
	}
	return s.settings, s.err
}
func (s *fakeSettings) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type fakeExtractor struct {
	mu     sync.Mutex
	calls  int
	ranges []pdf.PageRange
	result *pdf.ExtractionResult
	err    error
}

// ExtractWithMetadata records the range it gets. A result without pages (the shared
// harness only sets Text) comes back with its whole text as page 1, as the real
// extractor does for a one-page PDF.
func (e *fakeExtractor) ExtractWithMetadata(_ context.Context, r io.Reader, pageRange pdf.PageRange) (*pdf.ExtractionResult, error) {
	_, _ = io.Copy(io.Discard, r)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	e.ranges = append(e.ranges, pageRange)
	if e.err != nil || e.result == nil || e.result.Pages != nil {
		return e.result, e.err
	}
	res := *e.result
	res.Pages = []pdf.Page{{Number: 1, Text: res.Text}}
	return &res, nil
}

func (e *fakeExtractor) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

type fakeDownloader struct {
	mu    sync.Mutex
	calls int
	data  []byte
	err   error
}

func (d *fakeDownloader) fnCall(context.Context, string, int64) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return d.data, d.err
}

func (d *fakeDownloader) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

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
	if len(h.store.parkCalls) != 1 || h.store.parkCalls[0].phase != 0 || h.store.parkCalls[0].reasonCode != "fetch_pdf_service" {
		t.Fatalf("debía aparcar con fetch_pdf_service en phase 0: %+v", h.store.parkCalls)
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

func intPtr(v int) *int { return &v }

func TestFlow_Phase0PassesJobRangeAndSavesPages(t *testing.T) {
	h := newTestHarness(t)
	h.store.job.PageFrom = intPtr(3)
	h.store.job.PageTo = intPtr(4)
	page3 := "La independencia de Hispanoamérica fue un proceso largo y diverso."
	page4 := "Las juntas de gobierno nacieron en las principales ciudades del continente."
	h.extract.result = &pdf.ExtractionResult{
		Text:  page3 + "\n" + page4,
		Pages: []pdf.Page{{Number: 3, Text: page3}, {Number: 4, Text: page4}},
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(h.extract.ranges) != 1 || h.extract.ranges[0] != (pdf.PageRange{From: 3, To: 4}) {
		t.Fatalf("el rango del job debía llegar al extractor: %+v", h.extract.ranges)
	}
	if len(h.store.savedChunks) != 1 {
		t.Fatalf("trozos guardados = %d, quiero 1", len(h.store.savedChunks))
	}
	got := h.store.savedChunks[0]
	if got.PageFrom != 3 || got.PageTo != 4 {
		t.Fatalf("el trozo guardado debía decir de la página 3 a la 4: %+v", got)
	}
}

func TestFlow_Phase0WithoutRangeIsWholeDocument(t *testing.T) {
	h := newTestHarness(t)

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(h.extract.ranges) != 1 || h.extract.ranges[0] != (pdf.PageRange{}) {
		t.Fatalf("sin rango en el job, el extractor debía recibir el rango vacío: %+v", h.extract.ranges)
	}
	if len(h.store.savedChunks) != 1 || h.store.savedChunks[0].PageFrom != 1 || h.store.savedChunks[0].PageTo != 1 {
		t.Fatalf("el único trozo debía ir de la página 1 a la 1: %+v", h.store.savedChunks)
	}
}

func TestFlow_Phase0HalfRangeReachesExtractor(t *testing.T) {
	cases := []struct {
		name     string
		from, to *int
		want     pdf.PageRange
	}{
		{name: "solo page_from", from: intPtr(5), want: pdf.PageRange{From: 5}},
		{name: "solo page_to", to: intPtr(2), want: pdf.PageRange{To: 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			h.store.job.PageFrom, h.store.job.PageTo = tc.from, tc.to
			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("Process: %v", err)
			}
			if len(h.extract.ranges) != 1 || h.extract.ranges[0] != tc.want {
				t.Fatalf("rango en el extractor = %+v, quiero %+v", h.extract.ranges, tc.want)
			}
		})
	}
}
