package bootstrap

import (
	"context"
	"sync"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	workermetrics "github.com/EduGoGroup/edugo-worker/internal/infrastructure/metrics"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

// hostReopenState coordinates the warmup callback invoked when a host's readiness
// gate reopens after a pause so shutdown waits for any in-flight reopen warmup.
type hostReopenState struct {
	mu      sync.Mutex
	stopped bool
	fn      func()
	wg      sync.WaitGroup
}

func (s *hostReopenState) set(fn func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.fn = fn
	s.mu.Unlock()
}

func (s *hostReopenState) trigger() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped || s.fn == nil {
		s.mu.Unlock()
		return
	}
	fn := s.fn
	s.wg.Add(1)
	s.mu.Unlock()

	defer s.wg.Done()
	fn()
}

func (s *hostReopenState) stopAndWait() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.wg.Wait()
}

func (b *ResourceBuilder) buildHostReadiness(
	polHost policy.Host,
	hostCfg config.LLMHostConfig,
	rt *HostRuntime,
) (*hostReopenState, context.Context) {
	if !polHost.Probe.Enabled {
		rt.Gate = nil
		rt.Probe = nil
		b.logger.Info("sonda de salud de Ollama apagada", "host", polHost.Name)
		return nil, b.ctx
	}

	probe := readiness.NewVersionProbe([]string{hostCfg.BaseURL}, polHost.Probe.Timeout)
	rt.Probe = probe
	reopen := &hostReopenState{}
	gate := readiness.NewGate(readiness.GateConfig{
		Probe:           probe,
		Interval:        polHost.Probe.Interval,
		FailuresToPause: polHost.Probe.FailuresToPause,
		Logger:          b.logger,
		NewTicker:       b.newGateTicker,
		OnStateChange: func(paused bool) {
			if paused {
				rt.Loaded.Forget()
			}
			workermetrics.SetLocalInferencePaused(polHost.Name, paused)
		},
		OnReopen: reopen.trigger,
	})
	rt.Gate = gate
	rt.Turns.WithGate(gate)

	gateCtx, cancelGate := context.WithCancel(b.ctx)
	gateDone := gate.Start(gateCtx)
	b.addCleanup(func() error {
		cancelGate()
		<-gateDone
		reopen.stopAndWait()
		return nil
	})

	b.logger.Info("✅ Sonda de salud de Ollama iniciada",
		"host", polHost.Name,
		"interval", polHost.Probe.Interval.String(),
		"timeout", polHost.Probe.Timeout.String(),
		"failures_to_pause", polHost.Probe.FailuresToPause,
		"base_url", hostCfg.BaseURL,
	)
	return reopen, gateCtx
}

func (b *ResourceBuilder) registerHostReopenWarmup(
	ctx context.Context,
	reopen *hostReopenState,
	hostName, execName string,
	p *ollama.Provider,
) {
	if reopen == nil || p == nil {
		return
	}
	log := b.logger
	reopen.set(func() {
		runHostWarmup(ctx, log, hostName, execName, p)
	})
}
