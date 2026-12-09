package flow

// Kind identifies one of the worker inference flows ("material", "review", "prep").
type Kind string

// StepKind identifies a step within a flow and keys its policy row.
type StepKind string

// Outcome classifies the result of a single step attempt; zero is invalid on purpose.
type Outcome uint8

const (
	_ Outcome = iota
	Passed
	Retryable
	Fatal
	Degraded
	Waiting
)

// Cause classifies why an attempt failed ("quality", "time", "service", "data", "unknown").
type Cause string

const (
	CauseQuality Cause = "quality"
	CauseTime    Cause = "time"
	CauseService Cause = "service"
	CauseData    Cause = "data"
	CauseUnknown Cause = "unknown"
)

// Reason is a machine-readable reason code matching ^[a-z][a-z0-9_]{0,39}$.
type Reason string

const (
	ReasonShutdown      Reason = "shutdown"
	ReasonInvalidResult Reason = "invalid_result"
	ReasonNoTimeLeft    Reason = "no_time_left"
)

// Result carries the outcome of one step execution.
type Result[T any] struct {
	Outcome Outcome
	Cause   Cause  // required in Retryable and Fatal; empty otherwise
	Reason  Reason // required in Degraded and Waiting; declared in the flow's Spec
	Value   T
	Err     error // for the log; the engine never inspects it
}

// Pass constructs a Passed result carrying v.
func Pass[T any](v T) Result[T] {
	return Result[T]{Outcome: Passed, Value: v}
}

// Retry constructs a Retryable failure result with cause c and diagnostic error err.
func Retry[T any](c Cause, err error) Result[T] {
	return Result[T]{Outcome: Retryable, Cause: c, Err: err}
}

// Fail constructs a Fatal failure result with cause c and diagnostic error err.
func Fail[T any](c Cause, err error) Result[T] {
	return Result[T]{Outcome: Fatal, Cause: c, Err: err}
}

// Degrade constructs a Degraded result with declared Spec reason r and value v.
func Degrade[T any](r Reason, v T) Result[T] {
	return Result[T]{Outcome: Degraded, Reason: r, Value: v}
}

// Await constructs a Waiting result handing execution to a person with Spec reason r.
func Await[T any](r Reason) Result[T] {
	return Result[T]{Outcome: Waiting, Reason: r}
}

func isValidCause(c Cause) bool {
	switch c {
	case CauseQuality, CauseTime, CauseService, CauseData, CauseUnknown:
		return true
	default:
		return false
	}
}
