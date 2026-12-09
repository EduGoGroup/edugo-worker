package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// StatusError is a non-2xx answer of the paid provider, with its HTTP code. The body
// can be plain text (a proxy or gateway), so the code is kept apart from the message.
type StatusError struct {
	Code int
	Msg  string
}

// Error returns the message, as before the code was kept apart.
func (e *StatusError) Error() string { return e.Msg }

type translator struct{}

// NewTranslator builds the flow.Translator of the paid provider: 429, 5xx and the
// network are the service's; another 4xx is the request's (data); a cut or invalid
// output is quality; a timed out call is time.
func NewTranslator() flow.Translator { return translator{} }

// Cause classifies an error of the paid provider into a closed flow.Cause ("" for nil or
// a cancelled context: the engine reads the parent context itself).
func (translator) Cause(_ context.Context, err error) flow.Cause {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	if errors.Is(err, llm.ErrLLMQuality) {
		return flow.CauseQuality
	}
	var se *StatusError
	if errors.As(err, &se) {
		switch {
		case se.Code == 408 || se.Code == 429 || se.Code >= 500:
			return flow.CauseService
		case se.Code >= 400 && se.Code < 500:
			return flow.CauseData
		}
		return flow.CauseUnknown
	}
	if strings.Contains(err.Error(), "llm api request not sent") {
		return flow.CauseService
	}
	if isTimeout(err) {
		return flow.CauseTime
	}
	if isNetwork(err) {
		return flow.CauseService
	}
	return flow.CauseUnknown
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isNetwork(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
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
