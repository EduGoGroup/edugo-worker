package policy

import (
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// ErrInvalidPolicy marks an inference policy that fails parsing, merging, or validation.
var ErrInvalidPolicy = errors.New("invalid inference policy")

// DefaultDirs lists the default config directories searched for policy-<env>.json.
var DefaultDirs = []string{"./config", "../config"}

// Request specifies the environment name and search directories for Load.
type Request struct {
	Env  string
	Dirs []string
}

// Source describes the loaded policy metadata recorded at startup and in harness runs.
type Source struct {
	Version     int    `json:"version"`
	Environment string `json:"environment"`
	File        string `json:"file,omitempty"`
	Digest      string `json:"digest"`
}

// Class identifies an executor capability class.
type Class string

const (
	ClassGenerate Class = "generate"
	ClassEmbed    Class = "embed"
)

// Probe configures the cheap readiness probe of an Ollama host.
type Probe struct {
	Enabled         bool
	Interval        time.Duration
	Timeout         time.Duration
	FailuresToPause int
}

// Host configures one Ollama host in the policy.
type Host struct {
	Name              string
	Probe             Probe
	Warmup            string
	TimeoutsToService int
}

// Executor binds a host, model, and capability class with its calibrated output caps.
type Executor struct {
	Name       string
	Host       string
	Model      string
	Class      Class
	OutputCaps map[llm.CallKind]int
}

// Target names the level affected when a step exhausts its budget or fails definitively.
type Target string

const (
	TargetChild Target = "child"
	TargetItem  Target = "item"
	TargetStep  Target = "step"
	TargetFlow  Target = "flow"
)

// OnExhausted declares what happens when a step's retry budget is exhausted.
type OnExhausted struct {
	Target Target
	State  string
	Reason string
}

// Retry holds optional sampling overrides applied starting on attempt 2.
type Retry struct {
	Temperature *float64
	Seed        *int
}

// Step holds the policy row of a single step within a flow.
type Step struct {
	Attempts    int
	Timeout     time.Duration
	Retry       Retry
	OnExhausted OnExhausted
}

type flowPolicy struct {
	executors map[Class]string
	lock      time.Duration
	steps     map[string]Step
}

// Policy is an immutable, validated inference policy.
type Policy struct {
	version         int
	environment     string
	calibratedBy    map[string]string
	hosts           map[string]Host
	executors       map[string]Executor
	unknownAttempts int
	flows           map[string]flowPolicy
}

// Hosts returns the configured hosts sorted by name.
func (p Policy) Hosts() []Host {
	names := make([]string, 0, len(p.hosts))
	for name := range p.hosts {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]Host, 0, len(names))
	for _, name := range names {
		out = append(out, p.hosts[name])
	}
	return out
}

// Executor returns the named executor and true if it exists.
func (p Policy) Executor(name string) (Executor, bool) {
	ex, ok := p.executors[name]
	if !ok {
		return Executor{}, false
	}
	return cloneExecutor(ex), true
}

// Assigned returns the executor assigned to flow for class c.
func (p Policy) Assigned(flow string, c Class) (Executor, bool) {
	fp, ok := p.flows[flow]
	if !ok {
		return Executor{}, false
	}
	execName, ok := fp.executors[c]
	if !ok {
		return Executor{}, false
	}
	return p.Executor(execName)
}

// Row returns the step policy row for flow f and step s.
func (p Policy) Row(f, s string) (Step, bool) {
	fp, ok := p.flows[f]
	if !ok {
		return Step{}, false
	}
	row, ok := fp.steps[s]
	if !ok {
		return Step{}, false
	}
	return cloneStep(row), true
}

// FlowSteps returns the sorted step names configured for flow f.
func (p Policy) FlowSteps(f string) []string {
	fp, ok := p.flows[f]
	if !ok || len(fp.steps) == 0 {
		return nil
	}
	names := make([]string, 0, len(fp.steps))
	for name := range fp.steps {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Lock returns the claim lock of flow f (only flows.review declares one) and whether it is set.
func (p Policy) Lock(f string) (time.Duration, bool) {
	fp, ok := p.flows[f]
	if !ok || fp.lock <= 0 {
		return 0, false
	}
	return fp.lock, true
}

// UnknownAttempts returns unknown_cause.attempts.
func (p Policy) UnknownAttempts() int {
	return p.unknownAttempts
}

func cloneExecutor(ex Executor) Executor {
	if ex.OutputCaps != nil {
		ex.OutputCaps = maps.Clone(ex.OutputCaps)
	}
	return ex
}

func cloneStep(st Step) Step {
	if st.Retry.Temperature != nil {
		v := *st.Retry.Temperature
		st.Retry.Temperature = &v
	}
	if st.Retry.Seed != nil {
		v := *st.Retry.Seed
		st.Retry.Seed = &v
	}
	return st
}
