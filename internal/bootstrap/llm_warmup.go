package bootstrap

import (
	"context"
	"errors"
	"time"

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

// startLocalWarmup asks Ollama to load the generation model in the background
// (AR-MINT.3): one attempt, with its local turn, so the first real calls wait for the
// load in the queue and not on their 120 s clock. It never touches b.err: a failed
// warmup is a Warn and the first real call loads the model, as before. The cleanup
// cancels the attempt and waits for the goroutine, so nothing logs after the logger
// is synced.
func (b *ResourceBuilder) startLocalWarmup(p *ollama.Provider) {
	ctx, cancel := context.WithCancel(b.ctx)
	done := make(chan struct{})
	log := b.logger
	go func() {
		defer close(done)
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
	}()
	b.addCleanup(func() error {
		cancel()
		<-done
		return nil
	})
}
