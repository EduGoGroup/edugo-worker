package bootstrap

import (
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// coldLoadThreshold is the load time that tells a cold load or a model swap: from it on
// the line goes up to Info (AR-MINT.2, decision 7).
const coldLoadThreshold = time.Second

// observeModelCall writes one line per request opened against Ollama: kind, model,
// status, tokens and timings in milliseconds, the client clock and done_reason, with
// Ollama's names (AR-MINT.2). Never the prompt nor the output: they carry student text.
// Debug by default; Info on a load of 1 s or more, a done_reason that came and is not
// "stop", a non-2xx status or any failed request.
func observeModelCall(log logger.Logger, executor, host string) llm.ModelCallObserver {
	return func(c llm.ModelCall) {
		fields := []any{
			"executor", executor, "host", host,
			"kind", string(c.Kind), "model", c.Model, "status", c.Status,
			"prompt_eval_count", c.PromptEvalCount,
		}
		if c.PromptEvalCachedCount != nil {
			fields = append(fields, "prompt_eval_cached_count", *c.PromptEvalCachedCount)
		}
		fields = append(fields,
			"eval_count", c.EvalCount,
			"load_duration_ms", c.LoadDuration.Milliseconds(),
			"prompt_eval_duration_ms", c.PromptEvalDuration.Milliseconds(),
			"eval_duration_ms", c.EvalDuration.Milliseconds(),
			"total_duration_ms", c.TotalDuration.Milliseconds(),
			"wall_ms", c.Wall.Milliseconds(),
			"done_reason", c.DoneReason,
		)
		if c.ErrorKind != "" {
			fields = append(fields, "error_kind", c.ErrorKind)
		}
		if modelCallNeedsInfo(c) {
			log.Info("llamada a ollama", fields...)
			return
		}
		log.Debug("llamada a ollama", fields...)
	}
}

// modelCallNeedsInfo says whether a call is worth seeing without Debug on.
func modelCallNeedsInfo(c llm.ModelCall) bool {
	switch {
	case c.LoadDuration >= coldLoadThreshold:
		return true
	case c.DoneReason != "" && c.DoneReason != "stop":
		return true
	case c.Status < 200 || c.Status >= 300:
		return true
	default:
		return c.ErrorKind != ""
	}
}
