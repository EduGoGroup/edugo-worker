package flow

import "context"

// Attempt describes the 1-based attempt number and optional retry sampling overrides.
type Attempt struct {
	N           int
	Temperature *float64 // both nil on try 1
	Seed        *int
}

// Step is an atomic unit of work executed under a policy row by Run.
type Step[In, Out any] interface {
	Kind() StepKind
	Run(ctx context.Context, in In, at Attempt) Result[Out] // per-try deadline in ctx
}

// Translator maps an infrastructure or adapter error at the boundary to a closed Cause.
type Translator interface {
	Cause(ctx context.Context, err error) Cause
}

// FromError converts a (value, error) pair into a Result using tr to classify errors.
func FromError[T any](ctx context.Context, tr Translator, v T, err error) Result[T] {
	if err == nil {
		return Pass(v)
	}
	c := CauseUnknown
	if tr != nil {
		c = tr.Cause(ctx, err)
	}
	if c == CauseData {
		return Fail[T](c, err)
	}
	return Retry[T](c, err)
}
