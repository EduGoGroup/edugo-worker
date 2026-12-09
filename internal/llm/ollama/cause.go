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

// TimeoutCounter expone el conteo de timeouts consecutivos sin respuesta HTTP de Ollama.
type TimeoutCounter interface {
	TimedOutInARow() int
	TimeoutsToService() int
}

// Translator traduce errores del adaptador Ollama a causas cerradas del motor de flujo.
type Translator struct {
	probe        readiness.ProbeFunc
	timeouts     TimeoutCounter
	probeTimeout time.Duration
}

var _ flow.Translator = (*Translator)(nil)

// NewTranslator construye un flow.Translator para llamadas de generación y embeddings contra Ollama.
func NewTranslator(probe readiness.ProbeFunc, timeouts TimeoutCounter) *Translator {
	return &Translator{
		probe:        probe,
		timeouts:     timeouts,
		probeTimeout: defaultProbeTimeout,
	}
}

// Cause clasifica err en una flow.Cause cerrada ("" si nil o cancelación de contexto).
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
	// tryCtx ya venció cuando ocurre el timeout; desacoplamos la cancelación para
	// darle a la sonda (/api/version) su propio presupuesto corto de tiempo.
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
