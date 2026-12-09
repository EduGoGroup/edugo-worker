package bootstrap

import (
	"errors"
	"fmt"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

var workerFlows = []string{"material", "review", "prep"}

// LoadPolicy loads the inference policy for env and checks worker startup invariants:
// row timeouts must not exceed llm.local.timeout, and all three flows must share a single
// generate executor until AR-WORKER.5 introduces per-lane providers.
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

	matGen, ok := pol.Assigned("material", policy.ClassGenerate)
	if !ok {
		return fmt.Errorf("%w: flows.material.executors.generate missing", policy.ErrInvalidPolicy)
	}
	for _, f := range []string{"review", "prep"} {
		ex, ok := pol.Assigned(f, policy.ClassGenerate)
		if !ok || ex.Name != matGen.Name {
			return fmt.Errorf(
				"%w: flows.%s.executors.generate (%q) differs from flows.material.executors.generate (%q); a single generate executor is required until AR-WORKER.5",
				policy.ErrInvalidPolicy, f, ex.Name, matGen.Name,
			)
		}
	}

	baseCfg := cfg
	if baseCfg == nil {
		baseCfg = &config.Config{}
	}
	ceiling := baseCfg.GetLLMConfigWithDefaults().Local.Timeout
	for _, f := range workerFlows {
		for _, stepName := range pol.FlowSteps(f) {
			row, ok := pol.Row(f, stepName)
			if ok && row.Timeout > 0 && row.Timeout > ceiling {
				return fmt.Errorf(
					"%w: flows.%s.steps.%s.timeout (%s) exceeds llm.local.timeout (%s)",
					policy.ErrInvalidPolicy, f, stepName, row.Timeout, ceiling,
				)
			}
		}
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

func (b *ResourceBuilder) materialOutputCaps() map[llm.CallKind]int {
	gen, ok := b.effectivePolicy().Assigned("material", policy.ClassGenerate)
	if !ok {
		return nil
	}
	return gen.OutputCaps
}

func (b *ResourceBuilder) materialHost() (policy.Host, error) {
	pol := b.effectivePolicy()
	gen, ok := pol.Assigned("material", policy.ClassGenerate)
	if !ok {
		return policy.Host{}, fmt.Errorf("%w: flows.material.executors.generate missing", policy.ErrInvalidPolicy)
	}
	for _, h := range pol.Hosts() {
		if h.Name == gen.Host {
			return h, nil
		}
	}
	return policy.Host{}, fmt.Errorf("%w: host %q not found", policy.ErrInvalidPolicy, gen.Host)
}
