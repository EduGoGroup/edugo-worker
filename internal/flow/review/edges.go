package review

import (
	"context"
	"errors"
	"strings"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// Codes of the claim 409 that learning sends. ErrClaimConflict merges them into a single
// error; the body, which travels in the message, says which one it was.
const (
	claimConflictCodeActive     = "AI_REVIEW_CLAIM_ACTIVE"
	claimConflictCodeNotPending = "ATTEMPT_NOT_PENDING_REVIEW"
)

// learningEdges translates the errors of learning and of the settings (academic) into
// causes: it starts from m2m.NewTranslator (4xx to data; 408, 429, 5xx, network and
// deadline to service) and only adds the review 4xx that have a sentinel. The two 409s
// (the lock's and the one for a teacher who graded first) are resolved by the step before
// translating.
type learningEdges struct {
	base flow.Translator
}

// NewLearningTranslator builds the translator for the review's edges.
func NewLearningTranslator() flow.Translator {
	return learningEdges{base: m2m.NewTranslator()}
}

// Cause classifies an error from learning or from the settings.
func (t learningEdges) Cause(ctx context.Context, err error) flow.Cause {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	// The points the model proposed do not fit the question: this is the model's output,
	// not the request; with one attempt it runs out and the answer goes to the teacher.
	if errors.Is(err, m2m.ErrPointsOutOfRange) {
		return flow.CauseQuality
	}
	if errors.Is(err, m2m.ErrClaimConflict) || errors.Is(err, m2m.ErrAnswerNotReviewable) {
		return flow.CauseData
	}
	return t.base.Cause(ctx, err)
}

// claimConflictCause says which of learning's two causes brought the claim 409, by the
// code that travels in the error body. The abstention log carries it.
func claimConflictCause(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, claimConflictCodeActive):
		return "candado activo (otra entrega o el propio candado sin liberar)"
	case strings.Contains(msg, claimConflictCodeNotPending):
		return "el intento ya no está pendiente de revisión"
	default:
		return "desconocida"
	}
}
