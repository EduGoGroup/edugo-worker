package bootstrap

import (
	"context"
	"fmt"
	"slices"

	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

// HostRuntime holds the shared concurrency limiter, loaded-model tracker, and readiness
// state for one active Ollama host.
type HostRuntime struct {
	Name   string
	Turns  *inferencecap.Limiter
	Loaded *ollama.LoadedModel
	Gate   *readiness.Gate
	Probe  readiness.ProbeFunc
}

// LaneExecutors exposes the resolved generate/embed providers and host runtimes for a flow.
type LaneExecutors struct {
	Generate  *ollama.Provider
	Host      *HostRuntime
	Embed     *ollama.EmbedProvider
	EmbedHost *HostRuntime
}

type laneAssignment struct {
	flow  string
	class policy.Class
	exec  policy.Executor
}

type hostReadinessRef struct {
	reopen  *hostReopenState
	gateCtx context.Context
}

// WithExecutors builds the per-host runtimes, per-executor Ollama providers, per-host
// readiness probes/warmups, and per-lane bindings declared by the active policy.
func (b *ResourceBuilder) WithExecutors() *ResourceBuilder {
	if b.err != nil {
		return b
	}
	if b.logger == nil {
		b.err = fmt.Errorf("logger required before executors")
		return b
	}

	pol := b.effectivePolicy()
	if err := ValidateWorkerPolicy(pol, b.config); err != nil {
		b.err = err
		return b
	}
	llmCfg := b.config.GetLLMConfigWithDefaults()
	hostsCfg := llmCfg.Hosts

	polHosts := make(map[string]policy.Host, len(pol.Hosts()))
	for _, h := range pol.Hosts() {
		polHosts[h.Name] = h
	}

	assignments, activeHosts, activeExecs, err := collectActiveExecutors(pol, polHosts)
	if err != nil {
		b.err = err
		return b
	}

	b.hostRuntimes = make(map[string]*HostRuntime, len(activeHosts))
	b.genExecutors = make(map[string]*ollama.Provider)
	b.embedExecutors = make(map[string]*ollama.EmbedProvider)
	readinessRefs := make(map[string]hostReadinessRef, len(activeHosts))

	hostNames := sortedMapKeys(activeHosts)
	for _, hName := range hostNames {
		polHost := polHosts[hName]
		hostCfg := hostsCfg[hName].WithDefaults()
		turns := inferencecap.New(polHost.Name, hostCfg.MaxInFlight, b.observeInferenceWait)
		loaded := ollama.NewLoadedModel().WithLogger(b.logger, polHost.Name)
		rt := &HostRuntime{
			Name:   polHost.Name,
			Turns:  turns,
			Loaded: loaded,
		}
		reopen, gateCtx := b.buildHostReadiness(polHost, hostCfg, rt)
		b.hostRuntimes[polHost.Name] = rt
		readinessRefs[polHost.Name] = hostReadinessRef{reopen: reopen, gateCtx: gateCtx}

		b.logger.Info("✅ Host de inferencia configurado",
			"host", polHost.Name,
			"base_url", hostCfg.BaseURL,
			"max_in_flight", turns.Capacity(),
			"keep_alive", keepAliveLabel(hostCfg.KeepAlive),
			"timeout", hostCfg.Timeout.String(),
			"embed_timeout", hostCfg.EmbedTimeout.String(),
			"probe_enabled", polHost.Probe.Enabled,
			"warmup", polHost.Warmup,
			"timeouts_to_service", polHost.TimeoutsToService,
		)
	}

	for _, eName := range sortedMapKeys(activeExecs) {
		ex := activeExecs[eName]
		rt := b.hostRuntimes[ex.Host]
		hostCfg := hostsCfg[ex.Host].WithDefaults()
		polHost := polHosts[ex.Host]
		var rk ollama.ReadinessKicker
		if rt.Gate != nil {
			rk = rt.Gate
		}
		switch ex.Class {
		case policy.ClassGenerate:
			p := ollama.New(ollama.Config{
				BaseURL:           hostCfg.BaseURL,
				Model:             ex.Model,
				Timeout:           hostCfg.Timeout,
				Temperature:       llmCfg.Temperature,
				Limiter:           rt.Turns,
				Readiness:         rk,
				OnCall:            observeModelCall(b.logger, ex.Name, rt.Name),
				KeepAlive:         hostCfg.KeepAlive,
				OutputCaps:        ex.OutputCaps,
				Loaded:            rt.Loaded,
				TimeoutsToService: polHost.TimeoutsToService,
			})
			rt.Loaded.RegisterProvider(p, ex.Name)
			b.genExecutors[ex.Name] = p
		case policy.ClassEmbed:
			e := ollama.NewEmbedder(ollama.EmbedConfig{
				BaseURL:   hostCfg.BaseURL,
				Model:     ex.Model,
				Timeout:   hostCfg.EmbedTimeout,
				Limiter:   rt.Turns,
				Readiness: rk,
				OnCall:    observeModelCall(b.logger, ex.Name, rt.Name),
				KeepAlive: hostCfg.KeepAlive,
				Loaded:    rt.Loaded,
			})
			b.embedExecutors[ex.Name] = e
		}
	}

	for _, hName := range hostNames {
		polHost := polHosts[hName]
		if polHost.Warmup == "" {
			continue
		}
		gen := b.genExecutors[polHost.Warmup]
		ref := readinessRefs[hName]
		b.startHostWarmup(polHost.Name, polHost.Warmup, gen)
		b.registerHostReopenWarmup(ref.gateCtx, ref.reopen, polHost.Name, polHost.Warmup, gen)
	}

	b.lanes = make(map[string]LaneExecutors, len(workerFlows))
	for _, a := range assignments {
		lane := b.lanes[a.flow]
		switch a.class {
		case policy.ClassGenerate:
			lane.Generate = b.genExecutors[a.exec.Name]
			lane.Host = b.hostRuntimes[a.exec.Host]
		case policy.ClassEmbed:
			lane.Embed = b.embedExecutors[a.exec.Name]
			lane.EmbedHost = b.hostRuntimes[a.exec.Host]
		}
		b.lanes[a.flow] = lane
		b.logger.Info("✅ Ejecutor de carril asignado",
			"flow", a.flow,
			"class", string(a.class),
			"executor", a.exec.Name,
			"host", a.exec.Host,
			"model", a.exec.Model,
			"caps_calibrated", len(a.exec.OutputCaps) > 0,
		)
	}
	return b
}

// Lane returns the resolved executors and host runtimes for flow ("material", "review", or "prep").
func (b *ResourceBuilder) Lane(flow string) (LaneExecutors, error) {
	if len(b.lanes) == 0 {
		return LaneExecutors{}, fmt.Errorf("executors not initialized (call WithExecutors first)")
	}
	lane, ok := b.lanes[flow]
	if !ok {
		return LaneExecutors{}, fmt.Errorf("unknown lane flow %q", flow)
	}
	return lane, nil
}

func collectActiveExecutors(
	pol policy.Policy,
	polHosts map[string]policy.Host,
) ([]laneAssignment, map[string]bool, map[string]policy.Executor, error) {
	assignments := make([]laneAssignment, 0, 4)
	activeHosts := make(map[string]bool)
	activeExecs := make(map[string]policy.Executor)

	for _, f := range workerFlows {
		genEx, ok := pol.Assigned(f, policy.ClassGenerate)
		if !ok {
			return nil, nil, nil, fmt.Errorf("%w: flows.%s.executors.generate missing", policy.ErrInvalidPolicy, f)
		}
		assignments = append(assignments, laneAssignment{flow: f, class: policy.ClassGenerate, exec: genEx})
		activeHosts[genEx.Host] = true
		activeExecs[genEx.Name] = genEx

		if f == "material" {
			embEx, ok := pol.Assigned(f, policy.ClassEmbed)
			if !ok {
				return nil, nil, nil, fmt.Errorf("%w: flows.%s.executors.embed missing", policy.ErrInvalidPolicy, f)
			}
			assignments = append(assignments, laneAssignment{flow: f, class: policy.ClassEmbed, exec: embEx})
			activeHosts[embEx.Host] = true
			activeExecs[embEx.Name] = embEx
		}
	}

	for hName := range activeHosts {
		polHost, ok := polHosts[hName]
		if !ok {
			return nil, nil, nil, fmt.Errorf("%w: host %q not found in policy", policy.ErrInvalidPolicy, hName)
		}
		if polHost.Warmup != "" {
			wEx, ok := pol.Executor(polHost.Warmup)
			if !ok {
				return nil, nil, nil, fmt.Errorf("%w: hosts.%s.warmup %q not found", policy.ErrInvalidPolicy, hName, polHost.Warmup)
			}
			activeExecs[wEx.Name] = wEx
		}
	}

	return assignments, activeHosts, activeExecs, nil
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
