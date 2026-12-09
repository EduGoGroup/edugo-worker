package main

import (
	"fmt"
	"time"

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
