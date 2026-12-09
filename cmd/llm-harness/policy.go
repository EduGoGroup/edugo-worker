package main

import (
	"fmt"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

var harnessFlows = []string{"material", "review", "prep"}

// loadHarnessPolicy loads the inference policy for env using the same package as the worker
// and checks that no step row timeout exceeds the harness client timeout (-timeout).
func loadHarnessPolicy(env string, clientTimeout time.Duration, dirs []string) (policy.Policy, policy.Source, error) {
	pol, src, err := policy.Load(policy.Request{Env: env, Dirs: dirs})
	if err != nil {
		return policy.Policy{}, policy.Source{}, err
	}
	if clientTimeout <= 0 {
		clientTimeout = 120 * time.Second
	}
	for _, f := range harnessFlows {
		for _, stepName := range pol.FlowSteps(f) {
			row, ok := pol.Row(f, stepName)
			if ok && row.Timeout > 0 && row.Timeout > clientTimeout {
				return policy.Policy{}, policy.Source{}, fmt.Errorf(
					"%w: flows.%s.steps.%s.timeout (%s) exceeds -timeout (%s)",
					policy.ErrInvalidPolicy, f, stepName, row.Timeout, clientTimeout,
				)
			}
		}
	}
	return pol, src, nil
}

// harnessOutputCaps returns the output token caps of the material generate executor
// (until AR-WORKER.5 adds -executor, all three flows share gen_main).
func harnessOutputCaps(pol policy.Policy) (map[llm.CallKind]int, error) {
	matGen, ok := pol.Assigned("material", policy.ClassGenerate)
	if !ok {
		return nil, fmt.Errorf("%w: flows.material.executors.generate missing", policy.ErrInvalidPolicy)
	}
	for _, f := range []string{"review", "prep"} {
		ex, ok := pol.Assigned(f, policy.ClassGenerate)
		if !ok || ex.Name != matGen.Name {
			return nil, fmt.Errorf(
				"%w: flows.%s.executors.generate (%q) differs from flows.material.executors.generate (%q); single executor required until AR-WORKER.5",
				policy.ErrInvalidPolicy, f, ex.Name, matGen.Name,
			)
		}
	}
	return matGen.OutputCaps, nil
}
