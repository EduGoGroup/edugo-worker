package bootstrap

import (
	"context"
	"errors"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
)

// keepAliveLabel is keep_alive as the startup line shows it: a negative one is "forever"
// for Ollama, and the line says so.
func keepAliveLabel(d time.Duration) string {
	if d < 0 {
		return "para siempre (" + d.String() + ")"
	}
	return d.String()
}

// startHostWarmup asks Ollama to load the host's warmup model in the background
// (AR-MINT.3): one attempt, with its host turn, so the first real calls wait for the
// load in the queue and not on their HTTP timeout. It never touches b.err: a failed
// warmup is a Warn and the first real call loads the model. The cleanup cancels the
// attempt and waits for the goroutine, so nothing logs after the logger is synced.
func (b *ResourceBuilder) startHostWarmup(hostName, execName string, p *ollama.Provider) {
	if p == nil {
		return
	}
	ctx, cancel := context.WithCancel(b.ctx)
	done := make(chan struct{})
	log := b.logger
	go func() {
		defer close(done)
		runHostWarmup(ctx, log, hostName, execName, p)
	}()
	b.addCleanup(func() error {
		cancel()
		<-done
		return nil
	})
}

func runHostWarmup(ctx context.Context, log logger.Logger, hostName, execName string, p *ollama.Provider) {
	call, err := p.Warmup(ctx)
	switch {
	case err == nil:
		log.Info("modelo cargado",
			"host", hostName,
			"executor", execName,
			"model", call.Model,
			"previous", "",
			"load_duration_ms", call.LoadDuration.Milliseconds(),
			"wall_ms", call.Wall.Milliseconds(),
		)
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		log.Info("calentamiento cancelado al apagar",
			"host", hostName,
			"executor", execName,
			"error", err.Error(),
		)
	default:
		log.Warn("calentamiento fallido; el worker sigue",
			"host", hostName,
			"executor", execName,
			"error", err.Error(),
		)
	}
}
