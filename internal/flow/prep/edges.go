package prep

import (
	"context"
	"errors"
	"strings"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// sourceGoneMark is how the learning client words the 404 of prep-source. The client
// has no sentinel of its own for it: the status travels in the error text, before the
// body, under m2m.ErrLearningPermanent.
const sourceGoneMark = ": learning returned status 404:"

// learningEdges translates the errors of learning and of the settings (academic) into
// causes: it starts from m2m.NewTranslator (4xx to data; 408, 429, 5xx, network and
// deadline to service) and only adds the 409 of the hash, which the save step resolves
// before translating.
type learningEdges struct {
	base flow.Translator
}

// NewLearningTranslator builds the translator for the preparation's edges.
func NewLearningTranslator() flow.Translator {
	return learningEdges{base: m2m.NewTranslator()}
}

// Cause classifies an error from learning or from the settings.
func (t learningEdges) Cause(ctx context.Context, err error) flow.Cause {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	if errors.Is(err, m2m.ErrPrepHashConflict) {
		return flow.CauseData
	}
	return t.base.Cause(ctx, err)
}

// sourceGone says whether the error of GetPrepSource is its 404: the question was
// deleted and the preparation ends without work.
func sourceGone(err error) bool {
	if err == nil || !errors.Is(err, m2m.ErrLearningPermanent) {
		return false
	}
	// The status precedes the body; only the first occurrence of the wording counts.
	msg := err.Error()
	i := strings.Index(msg, ": learning returned status ")
	return i >= 0 && strings.HasPrefix(msg[i:], sourceGoneMark)
}
