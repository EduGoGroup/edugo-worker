package m2m

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

type translator struct {
	forDownload bool
}

// NewTranslator construye un flow.Translator para LearningPipelineClient y SettingsClient.
func NewTranslator() flow.Translator {
	return &translator{forDownload: false}
}

// NewDownloadTranslator construye un flow.Translator para DownloadFile en fetch_pdf (D4).
func NewDownloadTranslator() flow.Translator {
	return &translator{forDownload: true}
}

// Cause clasifica errores de clientes M2M y descargas en una flow.Cause cerrada.
func (t *translator) Cause(_ context.Context, err error) flow.Cause {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	if errors.Is(err, ErrLearningPermanent) ||
		errors.Is(err, ErrFileTooLarge) ||
		errors.Is(err, ErrPipelineConflict) {
		return flow.CauseData
	}

	msg := err.Error()
	if code, ok := parseStatusCode(msg, "returned status ", "pipeline status "); ok {
		switch {
		case code == 408 || code == 429 || code >= 500:
			return flow.CauseService
		case code >= 400 && code < 500:
			return flow.CauseData
		}
	}

	if isTimeoutError(err) {
		if t != nil && t.forDownload {
			return flow.CauseTime
		}
		return flow.CauseService
	}

	if isTransportError(err) {
		return flow.CauseService
	}

	if isEmptyArgValidation(msg) {
		return flow.CauseData
	}

	return flow.CauseUnknown
}

func isEmptyArgValidation(msg string) bool {
	if strings.Contains(msg, "status ") {
		return false
	}
	return strings.HasSuffix(msg, " vacío") || strings.HasSuffix(msg, " vacía")
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isTransportError(err error) bool {
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func parseStatusCode(msg string, prefixes ...string) (int, bool) {
	for _, prefix := range prefixes {
		idx := strings.Index(msg, prefix)
		if idx < 0 {
			continue
		}
		rest := msg[idx+len(prefix):]
		colon := strings.IndexByte(rest, ':')
		if colon <= 0 {
			continue
		}
		code, err := strconv.Atoi(rest[:colon])
		if err == nil {
			return code, true
		}
	}
	return 0, false
}
