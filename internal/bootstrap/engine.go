package bootstrap

import (
	"fmt"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/flow/prep"
	"github.com/EduGoGroup/edugo-worker/internal/flow/review"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

// FlowSpecs is the single list of the engine's flow specs: the worker, the harness and
// the integration tests build the engine with it.
func FlowSpecs() []flow.Spec {
	return []flow.Spec{material.Spec(), review.Spec(), prep.Spec()}
}

// NewFlowEngine builds an immutable flow.Engine validated against pol and specs,
// attaching a default observer that logs each attempt and warns on uncaught unknown causes.
func NewFlowEngine(pol policy.Policy, specs []flow.Spec, log logger.Logger, opts ...flow.Option) (*flow.Engine, error) {
	allOpts := make([]flow.Option, 0, 1+len(opts))
	allOpts = append(allOpts, flow.WithObserver(NewFlowObserver(log)))
	allOpts = append(allOpts, opts...)
	return flow.New(pol, specs, allOpts...)
}

// NewFlowObserver returns the single flow observer that logs each step attempt
// and warns on uncaught unknown causes.
func NewFlowObserver(log logger.Logger) flow.Observer {
	return func(ev flow.TryEvent) {
		if log == nil {
			return
		}
		if ev.Cause == flow.CauseUnknown {
			log.Warn(flow.LogUnknownUncaught,
				"flow", string(ev.Flow),
				"step", string(ev.Step),
				"try", ev.Try,
				"error", ev.Err,
			)
			return
		}
		if ev.Outcome == flow.Passed {
			log.Debug("intento de paso",
				"flow", string(ev.Flow),
				"step", string(ev.Step),
				"try", ev.Try,
				"outcome", "passed",
			)
			return
		}
		log.Info("intento de paso",
			"flow", string(ev.Flow),
			"step", string(ev.Step),
			"try", ev.Try,
			"outcome", ev.Outcome,
			"cause", string(ev.Cause),
			"reason", string(ev.Reason),
			"error", ev.Err,
		)
	}
}

func (b *ResourceBuilder) buildFlowEngine() error {
	if b.flowEngine != nil {
		return nil
	}
	eng, err := NewFlowEngine(b.effectivePolicy(), FlowSpecs(), b.logger)
	if err != nil {
		return fmt.Errorf("failed to build flow engine: %w", err)
	}
	b.flowEngine = eng
	return nil
}
