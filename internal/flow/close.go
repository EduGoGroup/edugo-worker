package flow

import "context"

// FlowState represents the final or parked state of a flow execution.
type FlowState uint8

const (
	_ FlowState = iota
	FlowDone
	FlowDoneDegraded
	FlowFailed
	FlowParked
	FlowWaiting
)

// FlowEnd summarizes the outcome of a flow execution.
type FlowEnd struct {
	State  FlowState
	Step   StepKind
	Cause  Cause
	Reason Reason
	Tally  Tally
}

// Flow is implemented by each inference flow ("material", "review", "prep").
type Flow[M any] interface {
	Spec() Spec
	Run(ctx context.Context, e *Engine, msg M) FlowEnd
}

// Close computes the terminal FlowState from child tallies, minimum threshold, and flow-level degradation.
func Close(t Tally, minimumMet, ownDegraded bool) FlowState {
	if t.Waiting > 0 {
		return FlowWaiting
	}
	if !minimumMet {
		return FlowFailed
	}
	if t.Degraded > 0 || t.Failed > 0 || ownDegraded {
		return FlowDoneDegraded
	}
	return FlowDone
}
