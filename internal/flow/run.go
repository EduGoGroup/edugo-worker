package flow

import (
	"context"
	"errors"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

// Effect tells the caller what action to take after a step settles.
type Effect uint8

const (
	_ Effect = iota
	Proceed
	DegradeStep
	DegradeItem
	DegradeChild
	FailChild
	HandToPerson
	FailFlow
	ParkFlow
)

// Settled holds the final decision of Run after applying retries and policy transitions.
type Settled[T any] struct {
	Effect   Effect
	Step     StepKind
	Cause    Cause
	Reason   Reason
	Attempts int
	Value    T
	Err      error
}

type clockDeadlineCtx struct {
	context.Context
	deadline time.Time
}

func (c clockDeadlineCtx) Deadline() (time.Time, bool) {
	return c.deadline, true
}

// Run executes step s under flow f's policy row without sleeping.
func Run[In, Out any](ctx context.Context, e *Engine, f Kind, s Step[In, Out], in In) Settled[Out] {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil {
		return Settled[Out]{Effect: FailFlow, Reason: ReasonInvalidResult, Err: ErrInvalidResult}
	}
	stepKind := s.Kind()
	if e == nil {
		return Settled[Out]{Effect: FailFlow, Step: stepKind, Reason: ReasonInvalidResult, Err: ErrInvalidResult}
	}
	row, ok := e.row(f, stepKind)
	if !ok {
		return Settled[Out]{Effect: FailFlow, Step: stepKind, Reason: ReasonInvalidResult, Err: ErrInvalidResult}
	}

	spent := 0
	unknownSpent := 0
	unknownCap := e.policy.UnknownAttempts()

	for tryNum := 1; ; tryNum++ {
		if parked, ok := checkParentBeforeTry[Out](ctx, e, stepKind, row.Timeout, spent); ok {
			return parked
		}

		tryCtx, cancel := makeTryContext(ctx, e, row.Timeout)
		at := makeAttempt(tryNum, row.Retry)
		res := s.Run(tryCtx, in, at)
		cancel()

		if parked, ok := checkParentAfterTry[Out](ctx, e, stepKind, res.Outcome, spent); ok {
			return parked
		}

		if !validResult(e, f, res) {
			return Settled[Out]{
				Effect:   FailFlow,
				Step:     stepKind,
				Reason:   ReasonInvalidResult,
				Attempts: spent,
				Err:      ErrInvalidResult,
			}
		}

		if e.observer != nil {
			e.observer(TryEvent{
				Flow:    f,
				Step:    stepKind,
				Try:     tryNum,
				Outcome: res.Outcome,
				Cause:   res.Cause,
				Reason:  res.Reason,
				Err:     res.Err,
			})
		}

		switch res.Outcome {
		case Passed:
			spent++
			return Settled[Out]{Effect: Proceed, Step: stepKind, Attempts: spent, Value: res.Value}
		case Degraded:
			spent++
			return Settled[Out]{Effect: Proceed, Step: stepKind, Reason: res.Reason, Attempts: spent, Value: res.Value, Err: res.Err}
		case Waiting:
			spent++
			return Settled[Out]{Effect: HandToPerson, Step: stepKind, Reason: res.Reason, Attempts: spent, Value: res.Value, Err: res.Err}
		case Retryable, Fatal:
			if res.Cause == CauseService {
				return Settled[Out]{
					Effect:   ParkFlow,
					Step:     stepKind,
					Cause:    CauseService,
					Reason:   Reason(string(stepKind) + "_service"),
					Attempts: spent,
					Err:      res.Err,
				}
			}
			spent++
			if res.Outcome == Fatal {
				return Settled[Out]{
					Effect:   fatalEffect(row.OnExhausted.Target),
					Step:     stepKind,
					Cause:    res.Cause,
					Reason:   Reason(row.OnExhausted.Reason + "_" + string(res.Cause)),
					Attempts: spent,
					Err:      res.Err,
				}
			}
			if res.Cause == CauseUnknown {
				unknownSpent++
			}
			exhausted := spent >= row.Attempts || (res.Cause == CauseUnknown && unknownCap > 0 && unknownSpent >= unknownCap)
			if !exhausted {
				continue
			}
			return Settled[Out]{
				Effect:   exhaustedEffect(row.OnExhausted),
				Step:     stepKind,
				Cause:    res.Cause,
				Reason:   Reason(row.OnExhausted.Reason + "_" + string(res.Cause)),
				Attempts: spent,
				Err:      res.Err,
			}
		}
	}
}

func checkParentBeforeTry[Out any](ctx context.Context, e *Engine, step StepKind, timeout time.Duration, spent int) (Settled[Out], bool) {
	if err := ctx.Err(); err != nil {
		reason := ReasonShutdown
		if errors.Is(err, context.DeadlineExceeded) {
			reason = ReasonNoTimeLeft
		}
		return Settled[Out]{Effect: ParkFlow, Step: step, Cause: CauseService, Reason: reason, Attempts: spent, Err: err}, true
	}
	if parentDL, ok := ctx.Deadline(); ok {
		rem := parentDL.Sub(e.now())
		if (timeout > 0 && rem < timeout) || (timeout <= 0 && rem <= 0) {
			return Settled[Out]{Effect: ParkFlow, Step: step, Cause: CauseService, Reason: ReasonNoTimeLeft, Attempts: spent, Err: ctx.Err()}, true
		}
	}
	return Settled[Out]{}, false
}

func checkParentAfterTry[Out any](ctx context.Context, e *Engine, step StepKind, out Outcome, spent int) (Settled[Out], bool) {
	if err := ctx.Err(); err != nil {
		reason := ReasonShutdown
		if errors.Is(err, context.DeadlineExceeded) {
			reason = ReasonNoTimeLeft
		}
		return Settled[Out]{Effect: ParkFlow, Step: step, Cause: CauseService, Reason: reason, Attempts: spent, Err: err}, true
	}
	if e.customClock && (out == Retryable || out == Fatal) {
		if parentDL, ok := ctx.Deadline(); ok && !e.now().Before(parentDL) {
			return Settled[Out]{Effect: ParkFlow, Step: step, Cause: CauseService, Reason: ReasonNoTimeLeft, Attempts: spent, Err: context.DeadlineExceeded}, true
		}
	}
	return Settled[Out]{}, false
}

func makeTryContext(ctx context.Context, e *Engine, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	baseCtx, cancel := context.WithTimeout(ctx, timeout)
	if !e.customClock {
		return baseCtx, cancel
	}
	wantDL := e.now().Add(timeout)
	if parentDL, ok := ctx.Deadline(); ok && parentDL.Before(wantDL) {
		wantDL = parentDL
	}
	return clockDeadlineCtx{Context: baseCtx, deadline: wantDL}, cancel
}

func makeAttempt(n int, r policy.Retry) Attempt {
	if n <= 1 {
		return Attempt{N: n}
	}
	at := Attempt{N: n}
	if r.Temperature != nil {
		v := *r.Temperature
		at.Temperature = &v
	}
	if r.Seed != nil {
		v := *r.Seed
		at.Seed = &v
	}
	return at
}

func validResult[T any](e *Engine, f Kind, res Result[T]) bool {
	switch res.Outcome {
	case Passed:
		return res.Cause == "" && res.Reason == ""
	case Retryable, Fatal:
		return isValidCause(res.Cause) && res.Reason == ""
	case Degraded, Waiting:
		return res.Cause == "" && res.Reason != "" && e.hasSpecReason(f, res.Reason)
	default:
		return false
	}
}

func fatalEffect(t policy.Target) Effect {
	switch t {
	case policy.TargetChild:
		return FailChild
	case policy.TargetItem:
		return DegradeItem
	case policy.TargetStep:
		return DegradeStep
	default:
		return FailFlow
	}
}

func exhaustedEffect(oe policy.OnExhausted) Effect {
	switch oe.Target {
	case policy.TargetChild:
		switch oe.State {
		case "degraded":
			return DegradeChild
		case "waiting_person":
			return HandToPerson
		default:
			return FailChild
		}
	case policy.TargetItem:
		return DegradeItem
	case policy.TargetStep:
		return DegradeStep
	default:
		return FailFlow
	}
}
