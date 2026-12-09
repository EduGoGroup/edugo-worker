package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// The paid provider's adapter: 429, 5xx and the network are the service's; another 4xx is
// the request's (data); a cut or invalid output is quality; a timed out call is time.
func TestTranslator_Causes(t *testing.T) {
	tr := NewTranslator()
	cases := []struct {
		name string
		err  error
		want flow.Cause
	}{
		{"nil", nil, ""},
		{"cancelado", context.Canceled, ""},
		{"calidad", fmt.Errorf("%w: no parseable", llm.ErrLLMQuality), flow.CauseQuality},
		{"429", &StatusError{Code: 429, Msg: "x"}, flow.CauseService},
		{"408", &StatusError{Code: 408, Msg: "x"}, flow.CauseService},
		{"500", &StatusError{Code: 500, Msg: "x"}, flow.CauseService},
		{"529 sobrecarga", &StatusError{Code: 529, Msg: "x"}, flow.CauseService},
		{"400", &StatusError{Code: 400, Msg: "x"}, flow.CauseData},
		{"401", &StatusError{Code: 401, Msg: "x"}, flow.CauseData},
		{"envuelto", fmt.Errorf("revisando: %w", &StatusError{Code: 503, Msg: "x"}), flow.CauseService},
		{"plazo", context.DeadlineExceeded, flow.CauseTime},
		{"conexión rechazada", fmt.Errorf("anthropic request failed: %w", syscall.ECONNREFUSED), flow.CauseService},
		{"EOF", io.ErrUnexpectedEOF, flow.CauseService},
		{"sin turno", errors.New("llm api request not sent: waiting for api inference turn: x"), flow.CauseService},
		{"otro", errors.New("algo raro"), flow.CauseUnknown},
	}
	for _, c := range cases {
		if got := tr.Cause(context.Background(), c.err); got != c.want {
			t.Errorf("%s: causa %q, se esperaba %q", c.name, got, c.want)
		}
	}
}

// A non-2xx answer keeps its code even when the body is plain text (a proxy or gateway):
// before, the JSON parse failed first and the code was lost in the message.
func TestCompleteAnthropic_StatusErrorKeepsCode(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   flow.Cause
	}{
		{http.StatusBadGateway, "<html>bad gateway</html>", flow.CauseService},
		{http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, flow.CauseService},
		{http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`, flow.CauseData},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		p, err := New(Config{Provider: ProviderAnthropic, Model: "m", APIKey: "test-key", BaseURL: srv.URL}) // edugo:not-a-secret
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.ReviewAnswer(context.Background(), llm.ReviewRequest{QuestionType: llm.QuestionTypeOpenEnded})
		srv.Close()
		var se *StatusError
		if !errors.As(err, &se) || se.Code != c.status {
			t.Fatalf("%d: se esperaba StatusError con el código, salió %v", c.status, err)
		}
		if got := NewTranslator().Cause(context.Background(), err); got != c.want {
			t.Fatalf("%d: causa %q, se esperaba %q", c.status, got, c.want)
		}
	}
}
