package flow

import "context"

// ChildState represents the terminal (or parked) state of one child unit of work.
type ChildState uint8

const (
	_ ChildState = iota
	ChildDone
	ChildDegraded
	ChildFailed
	ChildWaiting
	ChildParked     // not final
	ChildFlowFailed // not final: the flow must fail
)

// ChildEnd records how a child finished, along with its triggering step, cause, and reason.
type ChildEnd struct {
	State  ChildState
	Step   StepKind
	Cause  Cause
	Reason Reason
}

// Ended pairs a child item with its ChildEnd so a record step can persist it.
type Ended[C any] struct {
	Child C
	End   ChildEnd
}

// Tally counts the recorded terminal outcomes across children of a flow.
type Tally struct {
	Done, Degraded, Failed, Waiting int
}

// End converts a child-stopping or flow-stopping Settled result into a ChildEnd.
// FailChild maps to ChildFailed, FailFlow maps to ChildFlowFailed, and effects that
// allow the current child to continue (Proceed, DegradeStep, DegradeItem) return false.
func (s Settled[T]) End() (ChildEnd, bool) {
	switch s.Effect {
	case DegradeChild:
		return ChildEnd{State: ChildDegraded, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	case FailChild:
		return ChildEnd{State: ChildFailed, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	case FailFlow:
		return ChildEnd{State: ChildFlowFailed, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	case HandToPerson:
		return ChildEnd{State: ChildWaiting, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	case ParkFlow:
		return ChildEnd{State: ChildParked, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	default:
		return ChildEnd{}, false
	}
}

// Children runs kids sequentially, persisting each final child state via record before advancing.
// If run returns ChildParked or ChildFlowFailed, Children stops immediately without recording or
// counting that child. After record, only Proceed counts the child and continues; ParkFlow stops
// with ChildParked and any other effect stops with ChildFlowFailed without counting the child.
func Children[C any](
	ctx context.Context,
	e *Engine,
	f Kind,
	kids []C,
	run func(context.Context, C) ChildEnd,
	record Step[Ended[C], struct{}],
) (Tally, *ChildEnd) {
	var tally Tally
	for _, kid := range kids {
		end := run(ctx, kid)
		if end.State == ChildParked || end.State == ChildFlowFailed {
			return tally, &end
		}
		if record != nil {
			rec := Run(ctx, e, f, record, Ended[C]{Child: kid, End: end})
			switch rec.Effect {
			case Proceed:
			case ParkFlow:
				parked := ChildEnd{
					State:  ChildParked,
					Step:   rec.Step,
					Cause:  rec.Cause,
					Reason: rec.Reason,
				}
				return tally, &parked
			default:
				failed := ChildEnd{
					State:  ChildFlowFailed,
					Step:   rec.Step,
					Cause:  rec.Cause,
					Reason: rec.Reason,
				}
				return tally, &failed
			}
		}
		switch end.State {
		case ChildDone:
			tally.Done++
		case ChildDegraded:
			tally.Degraded++
		case ChildFailed:
			tally.Failed++
		case ChildWaiting:
			tally.Waiting++
		}
	}
	return tally, nil
}
