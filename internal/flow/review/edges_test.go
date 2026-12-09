package review

import (
	"context"
	"errors"
	"fmt"
	"testing"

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
		{"400 de puntos", fmt.Errorf("%w: x", m2m.ErrPointsOutOfRange), flow.CauseQuality},
		{"409 no revisable", fmt.Errorf("%w: x", m2m.ErrAnswerNotReviewable), flow.CauseData},
		{"409 del candado", fmt.Errorf("%w: x", m2m.ErrClaimConflict), flow.CauseData},
		{"otro 4xx", fmt.Errorf("%w: 422", m2m.ErrLearningPermanent), flow.CauseData},
		{"5xx", errors.New("learning returned status 503: caído"), flow.CauseService},
		{"429", errors.New("learning returned status 429: x"), flow.CauseService},
		{"red", fmt.Errorf("post: %w", errRefused), flow.CauseService},
		{"plazo", context.DeadlineExceeded, flow.CauseService},
	}
	for _, c := range cases {
		if got := tr.Cause(context.Background(), c.err); got != c.want {
			t.Errorf("%s: causa %q, se esperaba %q", c.name, got, c.want)
		}
	}
}

func TestClaimConflictCause(t *testing.T) {
	for code, want := range map[string]string{
		claimConflictCodeActive:     "candado activo (otra entrega o el propio candado sin liberar)",
		claimConflictCodeNotPending: "el intento ya no está pendiente de revisión",
		"OTRO":                      "desconocida",
	} {
		if got := claimConflictCause(fmt.Errorf("%w: %s", m2m.ErrClaimConflict, code)); got != want {
			t.Errorf("%s: %q", code, got)
		}
	}
}
