package bootstrap

import (
	"context"
	"errors"
	"sync"

	workermetrics "github.com/EduGoGroup/edugo-worker/internal/infrastructure/metrics"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
)

// localReopenState coordina el recalentamiento al reabrir la puerta local sin
// registrar cleanups fuera de orden ni competir con el apagado.
type localReopenState struct {
	mu     sync.Mutex
	closed bool
	fn     func()
	wg     sync.WaitGroup
}

func (s *localReopenState) set(fn func()) {
	s.mu.Lock()
	s.fn = fn
	s.mu.Unlock()
}

func (s *localReopenState) trigger() {
	s.mu.Lock()
	if s.closed || s.fn == nil {
		s.mu.Unlock()
		return
	}
	fn := s.fn
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		fn()
	}()
}

func (s *localReopenState) stopAndWait() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.wg.Wait()
}

// WithLocalReadiness arma la puerta y la sonda barata (GET /api/version) delante del
// modelo local (AR-MINT.4), leyendo hosts.<host>.probe de la política (AR-WORKER.3, D1).
// Con probe.enabled=false deja la puerta en nil, preservando la conducta sin sonda.
func (b *ResourceBuilder) WithLocalReadiness() *ResourceBuilder {
	if b.err != nil {
		return b
	}
	if b.logger == nil {
		b.err = errors.New("logger required before local readiness")
		return b
	}

	host, err := b.materialHost()
	if err != nil {
		b.err = err
		return b
	}
	probeCfg := host.Probe
	if !probeCfg.Enabled {
		b.logger.Info("sonda de salud de Ollama apagada", "host", host.Name)
		return b
	}

	llmCfg := b.config.GetLLMConfigWithDefaults()
	reopen := &localReopenState{}
	probe := readiness.NewVersionProbe([]string{llmCfg.Local.BaseURL, llmCfg.Embed.BaseURL}, probeCfg.Timeout)
	gate := readiness.NewGate(readiness.GateConfig{
		Probe:           probe,
		Interval:        probeCfg.Interval,
		FailuresToPause: probeCfg.FailuresToPause,
		Logger:          b.logger,
		OnStateChange:   workermetrics.SetLocalInferencePaused,
		OnReopen:        reopen.trigger,
	})

	gateCtx, cancelGate := context.WithCancel(b.ctx)
	gateDone := gate.Start(gateCtx)

	b.localReadiness = gate
	b.localReopen = reopen
	b.localGateCtx = gateCtx

	b.addCleanup(func() error {
		cancelGate()
		<-gateDone
		reopen.stopAndWait()
		return nil
	})

	b.logger.Info("✅ Sonda de salud de Ollama iniciada",
		"host", host.Name,
		"interval", probeCfg.Interval.String(),
		"timeout", probeCfg.Timeout.String(),
		"failures_to_pause", probeCfg.FailuresToPause,
		"local_base_url", llmCfg.Local.BaseURL,
		"embed_base_url", llmCfg.Embed.BaseURL,
	)
	return b
}

// registerLocalReopenWarmup programa un nuevo Warmup cuando Ollama vuelve tras una pausa,
// usando el contexto de la puerta y sin alterar el orden de cleanup.
func (b *ResourceBuilder) registerLocalReopenWarmup(p *ollama.Provider) {
	if b.localReopen == nil {
		return
	}
	ctx := b.localGateCtx
	log := b.logger
	b.localReopen.set(func() {
		call, err := p.Warmup(ctx)
		switch {
		case err == nil:
			log.Info("modelo cargado", "model", call.Model,
				"load_duration_ms", call.LoadDuration.Milliseconds(), "wall_ms", call.Wall.Milliseconds())
		case ctx.Err() != nil && errors.Is(err, ctx.Err()):
			log.Info("calentamiento cancelado al apagar", "error", err.Error())
		default:
			log.Warn("calentamiento fallido; el worker sigue", "error", err.Error())
		}
	})
}
