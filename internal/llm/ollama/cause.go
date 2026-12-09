package ollama

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
)

const defaultProbeTimeout = 3 * time.Second

// TimeoutCounter exposes consecutive timeouts without an HTTP response from Ollama.
type TimeoutCounter interface {
	TimedOutInARow() int
	TimeoutsToService() int
}

// Translator maps Ollama adapter errors to closed flow-engine causes.
type Translator struct {
	probe        readiness.ProbeFunc
	timeouts     TimeoutCounter
	probeTimeout time.Duration
}

var _ flow.Translator = (*Translator)(nil)

// NewTranslator builds a flow.Translator for Ollama generation and embedding calls.
func NewTranslator(probe readiness.ProbeFunc, timeouts TimeoutCounter) *Translator {
	return &Translator{
		probe:        probe,
		timeouts:     timeouts,
		probeTimeout: defaultProbeTimeout,
	}
}

// Cause classifies err into a closed flow.Cause ("" for nil or context cancellation).
// Requests aborted before HTTP send ("not sent", e.g. waiting on the limiter or readiness
// gate) map to CauseService so wait pressure never burns a step attempt as CauseTime; when
// the parent context itself expired, flow.Run overrides the step result with ReasonNoTimeLeft.
func (t *Translator) Cause(ctx context.Context, err error) flow.Cause {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	if errors.Is(err, llm.ErrLLMQuality) {
		return flow.CauseQuality
	}
	msg := err.Error()
	if strings.Contains(msg, "ollama embed returned ") && strings.Contains(msg, " vectors for ") {
		return flow.CauseQuality
	}
	if isNotSentError(msg) {
		return flow.CauseService
	}
	if isTimeoutError(err) {
		return t.classifyTimeout(ctx)
	}
	if code, ok := parseStatusCode(msg, "ollama returned status ", "ollama embed returned status "); ok {
		switch {
		case code == 408 || code == 429 || code >= 500:
			return flow.CauseService
		case code >= 400 && code < 500:
			return flow.CauseData
		}
	}
	if isTransportError(err) {
		return flow.CauseService
	}
	return flow.CauseUnknown
}

func isNotSentError(msg string) bool {
	return strings.Contains(msg, "ollama request not sent:") ||
		strings.Contains(msg, "ollama embed request not sent:") ||
		strings.Contains(msg, "ollama ensure loaded not sent:")
}

func (t *Translator) classifyTimeout(ctx context.Context) flow.Cause {
	if t == nil {
		return flow.CauseTime
	}
	if t.timeouts != nil {
		limit := t.timeouts.TimeoutsToService()
		if limit >= 2 && t.timeouts.TimedOutInARow() >= limit {
			return flow.CauseService
		}
	}
	if t.probe == nil {
		return flow.CauseTime
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := t.probeTimeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	// tryCtx is already expired when the timeout happens; detach cancellation so the
	// readiness probe (/api/version) runs under its own short time budget.
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if t.probe(probeCtx) == nil {
		return flow.CauseTime
	}
	return flow.CauseService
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
