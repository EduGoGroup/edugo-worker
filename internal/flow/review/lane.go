package review

import (
	"context"
	"fmt"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/openended"
	"github.com/EduGoGroup/edugo-worker/internal/shortanswer"
)

// ReviewLane es el carril por el que se resolvió una respuesta. Es el valor del campo
// `lane` del log de la revisión (HU-IA.2).
type ReviewLane string

const (
	// ReviewLaneList: corta con prep de lista (match determinista y pares).
	ReviewLaneList ReviewLane = "list"
	// ReviewLaneCriteria: larga con criterios (una llamada por criterio).
	ReviewLaneCriteria ReviewLane = "criteria"
	// ReviewLaneGlobal: juicio global del modelo.
	ReviewLaneGlobal ReviewLane = "global"
	// ReviewLaneBlankRule: respuesta en blanco resuelta por regla, sin modelo.
	ReviewLaneBlankRule ReviewLane = "blank_rule"
)

// ReviewLaneResult es lo que la revisión produce para UNA respuesta antes de escribirla:
// el resultado del modelo, los puntos y lo que costó.
type ReviewLaneResult struct {
	Result llm.ReviewResult
	Points float64
	// BlankByRule: la respuesta estaba en blanco y se resolvió por regla, sin modelo.
	BlankByRule bool
	// Lane: el carril que resolvió la respuesta. Se rellena también si la respuesta paró.
	Lane ReviewLane
	// LLMCalls: llamadas hechas al modelo; cuentan las que fallan y los reintentos.
	LLMCalls int
	// Duration: lo que tardó la revisión de la respuesta, sin la escritura en learning.
	Duration time.Duration
}

// Executor es el ejecutor de la revisión en un modo (local o api): el proveedor, su
// traductor de errores, el turno que se retiene durante el intento y la carga previa
// del modelo. Un Turns nil no espera; un Preload nil no carga.
type Executor struct {
	// Mode es "local" o "api"; en api la temperatura del reintento no viaja.
	Mode     string
	Provider llm.LLMProvider
	Cause    flow.Translator
	Turns    *inferencecap.Limiter
	Preload  func(context.Context) error
}

// StopError dice que una respuesta no se pudo corregir: un paso del modelo se agotó (la
// respuesta va a la docente), aparcó el flujo (servicio, sin plazo, apagado) o lo hizo
// fallar. End lleva el estado, el paso, la causa y el motivo del motor.
type StopError struct {
	End flow.ChildEnd
	Err error
}

// Error describe la parada con el motivo del motor y el último error del paso.
func (e *StopError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("revisión parada en %s: %s", e.End.Step, e.End.Reason)
	}
	return fmt.Sprintf("revisión parada en %s: %s: %v", e.End.Step, e.End.Reason, e.Err)
}

// Unwrap devuelve el último error del paso.
func (e *StopError) Unwrap() error { return e.Err }

// ReviewAnswerLane revisa una respuesta por el mismo camino que el flujo, con los pasos
// del motor eng (flows.review), sin escribir nada, sin candado y sin leer settings: la
// regla del blanco, el carril según el prep, las llamadas con sus intentos y la
// revalidación, y los puntos. Es la entrada que usa el arnés para medir el carril real.
// Si la respuesta no se pudo corregir devuelve un *StopError con el desenlace del motor.
func ReviewAnswerLane(ctx context.Context, eng *flow.Engine, ex Executor, ans m2m.PendingAnswer, log logger.Logger) (ReviewLaneResult, error) {
	out, end := resolveAnswer(ctx, eng, ex, ans, log)
	if end != nil {
		return out.ReviewLaneResult, &StopError{End: *end, Err: out.stopErr}
	}
	return out.ReviewLaneResult, nil
}

// LaneSteps are the review's model calls as engine steps (judge_pair, extract_ideas and
// check_criterion), for the lanes the harness measures outside the flow.
type LaneSteps interface {
	shortanswer.PairJudge
	openended.Steps
}

// NewLaneSteps builds the steps of one answer over eng's flows.review rows.
func NewLaneSteps(eng *flow.Engine, ex Executor, answerID string, log logger.Logger) LaneSteps {
	return modelSteps{eng: eng, ex: ex, prov: newMeteredProvider(ex.Provider, log, answerID), log: log}
}
