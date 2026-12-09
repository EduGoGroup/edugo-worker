package review

import (
	"context"
	"errors"
	"strings"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// Códigos del 409 de claim que manda learning. ErrClaimConflict los funde en un solo
// error; el cuerpo, que viaja en el mensaje, dice cuál fue.
const (
	claimConflictCodeActive     = "AI_REVIEW_CLAIM_ACTIVE"
	claimConflictCodeNotPending = "ATTEMPT_NOT_PENDING_REVIEW"
)

// learningEdges traduce los errores de learning y de los ajustes (academic) a causas:
// parte de m2m.NewTranslator (4xx a dato; 408, 429, 5xx, red y plazo a servicio) y solo
// añade los 4xx de la revisión que tienen centinela. Los dos 409 (el del candado y el de
// la docente que calificó antes) los resuelve el paso antes de traducir.
type learningEdges struct {
	base flow.Translator
}

// NewLearningTranslator construye el traductor de los bordes de la revisión.
func NewLearningTranslator() flow.Translator {
	return learningEdges{base: m2m.NewTranslator()}
}

// Cause clasifica un error de learning o de los ajustes.
func (t learningEdges) Cause(ctx context.Context, err error) flow.Cause {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	// Los puntos que propuso el modelo no caben en la pregunta: es la salida del modelo,
	// no la petición; con un intento se agota y la respuesta va a la docente.
	if errors.Is(err, m2m.ErrPointsOutOfRange) {
		return flow.CauseQuality
	}
	if errors.Is(err, m2m.ErrClaimConflict) || errors.Is(err, m2m.ErrAnswerNotReviewable) {
		return flow.CauseData
	}
	return t.base.Cause(ctx, err)
}

// claimConflictCause dice cuál de las dos causas de learning trajo el 409 de claim, por
// el código que viaja en el cuerpo del error. El log de abstención la lleva.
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
