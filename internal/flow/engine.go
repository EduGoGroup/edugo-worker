package flow

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

const (
	LogStepExhausted   = "paso agotado"
	LogFlowParked      = "flujo aparcado"
	LogUnknownUncaught = "causa desconocida sin traducir"
)

// ErrInvalidResult is returned when a step produces a malformed Result or is unregistered.
var ErrInvalidResult = errors.New("invalid step result")

var canonicalFlows = []Kind{"material", "review", "prep"}

// TryEvent reports a single completed attempt of a step to an Observer.
type TryEvent struct {
	Flow    Kind
	Step    StepKind
	Try     int
	Outcome Outcome
	Cause   Cause
	Reason  Reason
	Err     error
}

// Observer receives one TryEvent per validated attempt.
type Observer func(TryEvent)

// Spec declares the steps and flow-specific reasons owned by a flow.
type Spec struct {
	Flow    Kind
	Steps   []StepKind
	Reasons []Reason
}

type flowSpec struct {
	steps   map[StepKind]policy.Step
	reasons map[Reason]bool
}

// Engine executes steps purely according to a validated policy and flow specs.
type Engine struct {
	policy      policy.Policy
	flows       map[Kind]flowSpec
	reasons     []Reason
	observer    Observer
	now         func() time.Time
	customClock bool
}

// Option configures an Engine at construction time.
type Option func(*Engine)

// WithObserver registers an observer invoked once per validated try.
func WithObserver(o Observer) Option {
	return func(e *Engine) {
		e.observer = o
	}
}

// WithClock overrides the clock used by the engine for deadline calculations.
func WithClock(now func() time.Time) Option {
	return func(e *Engine) {
		if now != nil {
			e.now = now
			e.customClock = true
		}
	}
}

// New validates specs against p and constructs an immutable Engine.
func New(p policy.Policy, specs []Spec, opts ...Option) (*Engine, error) {
	if p.UnknownAttempts() < 1 || len(p.Hosts()) == 0 {
		return nil, fmt.Errorf("%w: uninitialized policy", policy.ErrInvalidPolicy)
	}
	flows := make(map[Kind]flowSpec, len(specs))
	closed := make(map[Reason]bool)

	for _, r := range policy.ReservedReasons() {
		closed[Reason(r)] = true
	}
	for _, r := range p.ExhaustedReasons() {
		closed[Reason(r)] = true
	}

	for _, sp := range specs {
		if !slices.Contains(canonicalFlows, sp.Flow) {
			return nil, fmt.Errorf("%w: unknown flow %q", policy.ErrInvalidPolicy, sp.Flow)
		}
		if _, dup := flows[sp.Flow]; dup {
			return nil, fmt.Errorf("%w: duplicate flow spec %q", policy.ErrInvalidPolicy, sp.Flow)
		}
		stepMap := make(map[StepKind]policy.Step, len(sp.Steps))
		for _, sk := range sp.Steps {
			if sk == "" {
				return nil, fmt.Errorf("%w: empty step in flow %q", policy.ErrInvalidPolicy, sp.Flow)
			}
			if _, dup := stepMap[sk]; dup {
				return nil, fmt.Errorf("%w: duplicate step %q in flow %q", policy.ErrInvalidPolicy, sk, sp.Flow)
			}
			row, ok := p.Row(string(sp.Flow), string(sk))
			if !ok {
				return nil, fmt.Errorf("%w: step %q.%q has no policy row", policy.ErrInvalidPolicy, sp.Flow, sk)
			}
			svcReason := string(sk) + "_service"
			if !policy.ValidReason(svcReason) || policy.IsReservedReason(svcReason) {
				return nil, fmt.Errorf("%w: invalid service reason %q", policy.ErrInvalidPolicy, svcReason)
			}
			closed[Reason(svcReason)] = true
			stepMap[sk] = row
		}
		flows[sp.Flow] = flowSpec{
			steps:   stepMap,
			reasons: make(map[Reason]bool, len(sp.Reasons)),
		}
	}

	for _, cf := range canonicalFlows {
		for _, rowStep := range p.FlowSteps(string(cf)) {
			fs, ok := flows[cf]
			if !ok {
				return nil, fmt.Errorf("%w: policy row %q.%q has no flow spec", policy.ErrInvalidPolicy, cf, rowStep)
			}
			if _, ok := fs.steps[StepKind(rowStep)]; !ok {
				return nil, fmt.Errorf("%w: policy row %q.%q not declared in spec", policy.ErrInvalidPolicy, cf, rowStep)
			}
		}
	}

	for _, sp := range specs {
		fs := flows[sp.Flow]
		for _, r := range sp.Reasons {
			if !policy.ValidReason(string(r)) {
				return nil, fmt.Errorf("%w: invalid spec reason %q in flow %q", policy.ErrInvalidPolicy, r, sp.Flow)
			}
			if closed[r] {
				return nil, fmt.Errorf("%w: colliding spec reason %q in flow %q", policy.ErrInvalidPolicy, r, sp.Flow)
			}
			closed[r] = true
			fs.reasons[r] = true
		}
	}

	reasons := make([]Reason, 0, len(closed))
	for r := range closed {
		reasons = append(reasons, r)
	}
	slices.Sort(reasons)

	eng := &Engine{
		policy:  p,
		flows:   flows,
		reasons: reasons,
		now:     time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(eng)
		}
	}
	return eng, nil
}

// Reasons returns a sorted copy of the closed set of all possible reason codes.
func (e *Engine) Reasons() []Reason {
	return slices.Clone(e.reasons)
}

func (e *Engine) row(f Kind, s StepKind) (policy.Step, bool) {
	fs, ok := e.flows[f]
	if !ok {
		return policy.Step{}, false
	}
	row, ok := fs.steps[s]
	return row, ok
}

func (e *Engine) hasSpecReason(f Kind, r Reason) bool {
	fs, ok := e.flows[f]
	if !ok {
		return false
	}
	return fs.reasons[r]
}
