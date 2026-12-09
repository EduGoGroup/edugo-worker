package m2m

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

func TestLearningCause_DataErrors(t *testing.T) {
	tr := NewTranslator()
	dlTr := NewDownloadTranslator()
	ctx := context.Background()

	cases := []struct {
		name string
		tr   flow.Translator
		err  error
	}{
		{name: "4xx learning", tr: tr, err: fmt.Errorf("%w: pipeline status 404: not found", ErrLearningPermanent)},
		{name: "4xx settings", tr: tr, err: errors.New("settings returned status 404: school not found")},
		{name: "400 settings", tr: tr, err: errors.New("settings returned status 400: bad request")},
		{name: "ErrPipelineConflict", tr: tr, err: fmt.Errorf("%w: ya cerrado", ErrPipelineConflict)},
		{name: "ErrFileTooLarge", tr: dlTr, err: fmt.Errorf("%w (límite 10 bytes)", ErrFileTooLarge)},
		{name: "403 download", tr: dlTr, err: fmt.Errorf("%w: download returned status 403: expired", ErrLearningPermanent)},
		{name: "job_id vacío", tr: tr, err: errors.New("job_id vacío")},
		{name: "chunk_id vacío", tr: tr, err: errors.New("chunk_id vacío")},
		{name: "school_id vacío", tr: tr, err: errors.New("school_id vacío")},
		{name: "url vacía", tr: dlTr, err: errors.New("url vacía")},
	}

	for _, tc := range cases {
		if got := tc.tr.Cause(ctx, tc.err); got != flow.CauseData {
			t.Errorf("%s: se esperaba %q, salió %q (err=%v)", tc.name, flow.CauseData, got, tc.err)
		}
	}
}

func TestLearningCause_ServiceErrors(t *testing.T) {
	tr := NewTranslator()
	dlTr := NewDownloadTranslator()
	ctx := context.Background()

	cases := []struct {
		name string
		tr   flow.Translator
		err  error
	}{
		{name: "5xx pipeline", tr: tr, err: errors.New("pipeline returned status 500: internal error")},
		{name: "503 settings", tr: tr, err: errors.New("settings returned status 503: unavailable")},
		{name: "503 download", tr: dlTr, err: errors.New("download returned status 503: unavailable")},
		{name: "429 pipeline", tr: tr, err: errors.New("pipeline returned status 429: rate limit")},
		{name: "408 download", tr: dlTr, err: errors.New("download returned status 408: request timeout")},
		{name: "500 con cuerpo con palabra vacío", tr: tr, err: errors.New("pipeline returned status 500: campo vacío")},
		{name: "connection refused", tr: tr, err: &url.Error{Op: "Get", URL: "http://127.0.0.1:1", Err: syscall.ECONNREFUSED}},
		{name: "UnexpectedEOF", tr: tr, err: fmt.Errorf("reading learning response: %w", io.ErrUnexpectedEOF)},
		{name: "EOF download", tr: dlTr, err: fmt.Errorf("reading download body: %w", io.EOF)},
		{name: "timeout M2M", tr: tr, err: fmt.Errorf("learning request failed: %w", context.DeadlineExceeded)},
		{name: "url.Error timeout M2M", tr: tr, err: &url.Error{Op: "Post", URL: "http://x", Err: context.DeadlineExceeded}},
	}

	for _, tc := range cases {
		if got := tc.tr.Cause(ctx, tc.err); got != flow.CauseService {
			t.Errorf("%s: se esperaba %q, salió %q (err=%v)", tc.name, flow.CauseService, got, tc.err)
		}
	}
}

func TestLearningCause_DownloadTimeoutIsTime(t *testing.T) {
	dlTr := NewDownloadTranslator()
	ctx := context.Background()

	for _, err := range []error{
		context.DeadlineExceeded,
		fmt.Errorf("download request failed: %w", context.DeadlineExceeded),
		&url.Error{Op: "Get", URL: "https://cdn.example/f.pdf", Err: context.DeadlineExceeded},
	} {
		if got := dlTr.Cause(ctx, err); got != flow.CauseTime {
			t.Errorf("download timeout (%v): se esperaba %q, salió %q", err, flow.CauseTime, got)
		}
	}
}

func TestLearningCause_DownloadUnexpectedEOFViaHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer srv.Close()

	_, err := DownloadFile(context.Background(), srv.URL, 1024)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("se esperaba io.ErrUnexpectedEOF, salió: %v", err)
	}
	if got := NewDownloadTranslator().Cause(context.Background(), err); got != flow.CauseService {
		t.Fatalf("se esperaba %q, salió %q", flow.CauseService, got)
	}
}

func TestLearningCause_CanceledAndUnknown(t *testing.T) {
	tr := NewTranslator()
	dlTr := NewDownloadTranslator()

	for _, translator := range []flow.Translator{tr, dlTr} {
		if got := translator.Cause(context.Background(), nil); got != "" {
			t.Errorf("nil: se esperaba \"\", salió %q", got)
		}
		if got := translator.Cause(context.Background(), fmt.Errorf("request failed: %w", context.Canceled)); got != "" {
			t.Errorf("canceled: se esperaba \"\", salió %q", got)
		}
		if got := translator.Cause(context.Background(), errors.New("parsing learning response: invalid char")); got != flow.CauseUnknown {
			t.Errorf("unknown: se esperaba %q, salió %q", flow.CauseUnknown, got)
		}
	}
}
