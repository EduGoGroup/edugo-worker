package prep

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// Each learning answer gives its cause.
func TestLearningTranslator_Causes(t *testing.T) {
	tr := NewLearningTranslator()
	cases := []struct {
		name string
		err  error
		want flow.Cause
	}{
		{"nil", nil, ""},
		{"cancelado", context.Canceled, ""},
		{"409 del hash", fmt.Errorf("%w: x", m2m.ErrPrepHashConflict), flow.CauseData},
		{"404", errLearning404, flow.CauseData},
		{"otro 4xx", errLearning422, flow.CauseData},
		{"5xx", errLearning503, flow.CauseService},
		{"429", errors.New("learning returned status 429: x"), flow.CauseService},
		{"5xx de save-prep", errors.New("save-prep returned status 502: x"), flow.CauseService},
		{"red", fmt.Errorf("put: %w", errRefused), flow.CauseService},
		{"plazo", context.DeadlineExceeded, flow.CauseService},
		{"sin traducir", errUntracked, flow.CauseUnknown},
	}
	for _, c := range cases {
		if got := tr.Cause(context.Background(), c.err); got != c.want {
			t.Errorf("%s: causa %q, se esperaba %q", c.name, got, c.want)
		}
	}
}

type staticToken struct{}

func (staticToken) Token() (string, error) { return "token", nil }

// sourceGone is pinned against the real client: only the 404 of prep-source means the
// question was deleted; any other status is not «gone».
func TestSourceGone_AgainstTheRealClient(t *testing.T) {
	for _, tc := range []struct {
		status int
		gone   bool
	}{
		{http.StatusNotFound, true},
		{http.StatusForbidden, false},
		{http.StatusUnprocessableEntity, false},
		{http.StatusServiceUnavailable, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(`{"error":"x","code":"404 dentro del cuerpo"}`))
		}))
		client := m2m.NewLearningPrepClient(m2m.LearningPrepClientConfig{
			BaseURL: srv.URL, Timeout: 2 * time.Second, TokenProvider: staticToken{},
		})
		_, err := client.GetPrepSource(context.Background(), "q-1")
		srv.Close()
		if err == nil {
			t.Fatalf("status %d: se esperaba error", tc.status)
		}
		if got := sourceGone(err); got != tc.gone {
			t.Errorf("status %d: sourceGone=%v, se esperaba %v (%v)", tc.status, got, tc.gone, err)
		}
	}
	if sourceGone(nil) || sourceGone(errors.New("learning returned status 404: sin centinela")) {
		t.Error("sin error, o sin el centinela permanente, no es «borrada»")
	}
}
