package bootstrap

import (
	"errors"
	"fmt"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

var workerFlows = []string{"material", "review", "prep"}

// LoadPolicy loads the inference policy for env and checks worker startup invariants:
// every referenced host exists in llm.hosts and row timeouts do not exceed their host timeout.
func LoadPolicy(cfg *config.Config, env string, dirs []string) (policy.Policy, policy.Source, error) {
	pol, src, err := policy.Load(policy.Request{Env: env, Dirs: dirs})
	if err != nil {
		return policy.Policy{}, policy.Source{}, err
	}
	if err := ValidateWorkerPolicy(pol, cfg); err != nil {
		return policy.Policy{}, policy.Source{}, err
	}
	return pol, src, nil
}

// ValidateWorkerPolicy enforces startup constraints between a validated Policy and worker Config.
func ValidateWorkerPolicy(pol policy.Policy, cfg *config.Config) error {
	if pol.UnknownAttempts() < 1 || len(pol.Hosts()) == 0 {
		return fmt.Errorf("%w: uninitialized policy", policy.ErrInvalidPolicy)
	}

	baseCfg := cfg
	if baseCfg == nil {
		baseCfg = &config.Config{}
	}
	hostsCfg := baseCfg.GetLLMConfigWithDefaults().Hosts

	for _, f := range workerFlows {
		genEx, ok := pol.Assigned(f, policy.ClassGenerate)
		if !ok {
			return fmt.Errorf("%w: flows.%s.executors.generate missing", policy.ErrInvalidPolicy, f)
		}
		if _, exists := hostsCfg[genEx.Host]; !exists {
			return fmt.Errorf("%w: host %q is missing in llm.hosts", policy.ErrInvalidPolicy, genEx.Host)
		}
		if embEx, ok := pol.Assigned(f, policy.ClassEmbed); ok {
			if _, exists := hostsCfg[embEx.Host]; !exists {
				return fmt.Errorf("%w: host %q is missing in llm.hosts", policy.ErrInvalidPolicy, embEx.Host)
			}
		}
	}
	for _, h := range pol.Hosts() {
		if h.Warmup != "" {
			if _, exists := hostsCfg[h.Name]; !exists {
				return fmt.Errorf("%w: host %q is missing in llm.hosts", policy.ErrInvalidPolicy, h.Name)
			}
		}
	}

	if err := validateRescueAgainstLock(pol, baseCfg); err != nil {
		return err
	}

	for _, f := range workerFlows {
		genEx, _ := pol.Assigned(f, policy.ClassGenerate)
		ceiling := hostsCfg[genEx.Host].WithDefaults().Timeout
		for _, stepName := range pol.FlowSteps(f) {
			row, ok := pol.Row(f, stepName)
			if ok && row.Timeout > 0 && row.Timeout > ceiling {
				return fmt.Errorf(
					"%w: flows.%s.steps.%s.timeout (%s) exceeds llm.hosts.%s.timeout (%s)",
					policy.ErrInvalidPolicy, f, stepName, row.Timeout, genEx.Host, ceiling,
				)
			}
		}
	}
	return nil
}

// validateRescueAgainstLock checks that the rescue's minimum age exceeds the review lock
// (flows.review.lock): otherwise the sweep would republish an attempt still under review
// (learning answers 400). An invalid ai_rescue block is config.Load's error, not this one.
func validateRescueAgainstLock(pol policy.Policy, cfg *config.Config) error {
	lock, ok := pol.Lock("review")
	if !ok {
		return nil
	}
	rescue, err := cfg.AIRescue.Settings()
	if err != nil {
		return nil
	}
	if rescue.MinAge.Truncate(time.Second) <= lock {
		return fmt.Errorf("%w: ai_rescue.min_age=%s (AI_RESCUE_MIN_AGE) debe superar los %s del candado (flows.review.lock)",
			config.ErrInvalidAIRescue, rescue.MinAge, lock)
	}
	return nil
}

// WithPolicy attaches a validated inference policy to the builder and logs its startup metadata.
func (b *ResourceBuilder) WithPolicy(pol policy.Policy, src policy.Source) *ResourceBuilder {
	if b.err != nil {
		return b
	}
	if b.logger == nil {
		b.err = errors.New("logger required before policy")
		return b
	}
	if err := ValidateWorkerPolicy(pol, b.config); err != nil {
		b.err = err
		return b
	}
	b.policy = &pol
	b.logger.Info("✅ Política de inferencia cargada",
		"policy_version", src.Version,
		"policy_env", src.Environment,
		"policy_file", src.File,
		"policy_digest", src.Digest,
	)
	return b
}

func (b *ResourceBuilder) effectivePolicy() policy.Policy {
	if b.policy != nil {
		return *b.policy
	}
	return policy.Default()
}
