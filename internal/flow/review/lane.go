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

// ReviewLane is the lane through which an answer was resolved. It is the value of the
// `lane` field of the review log (HU-IA.2).
type ReviewLane string

const (
	// ReviewLaneList: short with a list prep (deterministic match and pairs).
	ReviewLaneList ReviewLane = "list"
	// ReviewLaneCriteria: long with criteria (one call per criterion).
	ReviewLaneCriteria ReviewLane = "criteria"
	// ReviewLaneGlobal: global judgment by the model.
	ReviewLaneGlobal ReviewLane = "global"
	// ReviewLaneBlankRule: blank answer resolved by rule, without the model.
	ReviewLaneBlankRule ReviewLane = "blank_rule"
)

// ReviewLaneResult is what the review produces for ONE answer before it is written: the
// model's result, the points and what it cost.
type ReviewLaneResult struct {
	Result llm.ReviewResult
	Points float64
	// BlankByRule: the answer was blank and was resolved by rule, without the model.
	BlankByRule bool
	// Lane: the lane that resolved the answer. It is also filled in if the answer stopped.
	Lane ReviewLane
	// LLMCalls: calls made to the model; failed calls and retries count.
	LLMCalls int
	// Duration: how long the review of the answer took, without the write to learning.
	Duration time.Duration
}

// Executor is the review's executor in one mode (local or api): the provider, its error
// translator, the turn held during the attempt and the model's preload. A nil Turns does
// not wait; a nil Preload does not load.
type Executor struct {
	// Mode is "local" or "api"; in api the retry temperature is not sent.
	Mode     string
	Provider llm.LLMProvider
	Cause    flow.Translator
	Turns    *inferencecap.Limiter
	Preload  func(context.Context) error
}

// StopError says that an answer could not be graded: a model step ran out of attempts
// (the answer goes to the teacher), parked the flow (service, out of time, shutdown) or
// made it fail. End carries the engine's state, step, cause and reason.
type StopError struct {
	End flow.ChildEnd
	Err error
}

// Error describes the stop with the engine's reason and the step's last error.
func (e *StopError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("revisión parada en %s: %s", e.End.Step, e.End.Reason)
	}
	return fmt.Sprintf("revisión parada en %s: %s: %v", e.End.Step, e.End.Reason, e.Err)
}

// Unwrap returns the step's last error.
func (e *StopError) Unwrap() error { return e.Err }

// ReviewAnswerLane reviews an answer along the same path as the flow, with the steps of
// the engine eng (flows.review), writing nothing, without the lock and without reading
// settings: the blank rule, the lane according to the prep, the calls with their attempts
// and the revalidation, and the points. It is the entry point the harness uses to measure
// the real lane. If the answer could not be graded it returns a *StopError with the
// engine's outcome.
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
