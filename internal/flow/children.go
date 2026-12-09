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
	ChildParked // not final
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
// Effects that allow the current child to continue (Proceed, DegradeStep, DegradeItem) return false.
func (s Settled[T]) End() (ChildEnd, bool) {
	switch s.Effect {
	case DegradeChild:
		return ChildEnd{State: ChildDegraded, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	case FailChild, FailFlow:
		return ChildEnd{State: ChildFailed, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	case HandToPerson:
		return ChildEnd{State: ChildWaiting, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	case ParkFlow:
		return ChildEnd{State: ChildParked, Step: s.Step, Cause: s.Cause, Reason: s.Reason}, true
	default:
		return ChildEnd{}, false
	}
}

// Children runs kids sequentially, persisting each final child state via record before advancing.
// If a child parks (or recording parks/fails), Children stops immediately without counting that child.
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
		if end.State == ChildParked {
			return tally, &end
		}
		if record != nil {
			rec := Run(ctx, e, f, record, Ended[C]{Child: kid, End: end})
			if rec.Effect == ParkFlow {
				parked := ChildEnd{
					State:  ChildParked,
					Step:   rec.Step,
					Cause:  rec.Cause,
					Reason: rec.Reason,
				}
				return tally, &parked
			}
			if rec.Effect == FailFlow || rec.Effect == FailChild {
				failed := ChildEnd{
					State:  ChildFailed,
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
