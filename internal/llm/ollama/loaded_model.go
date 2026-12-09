package ollama

import (
	"context"
	"fmt"
	"sync"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// LoadedModel tracks which model is currently loaded on a shared Ollama host
// so providers sharing that host can pre-load their model inside the turn
// before opening a generation call.
type LoadedModel struct {
	mu        sync.Mutex
	model     string
	epoch     uint64
	log       logger.Logger
	host      string
	executors map[*Provider]string
}

// NewLoadedModel creates a new host-scoped loaded model tracker.
func NewLoadedModel() *LoadedModel {
	return &LoadedModel{
		executors: make(map[*Provider]string),
	}
}

// WithLogger attaches a logger and host identifier used when logging model
// loads and pre-load failures. Safe to call on a nil receiver or with a nil logger.
func (m *LoadedModel) WithLogger(log logger.Logger, host string) *LoadedModel {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	m.log = log
	m.host = host
	m.mu.Unlock()
	return m
}

// RegisterProvider associates a provider with its executor name for structured
// model-load logs. Safe to call on a nil receiver or with a nil provider.
func (m *LoadedModel) RegisterProvider(p *Provider, executor string) {
	if m == nil || p == nil {
		return
	}
	m.mu.Lock()
	if m.executors == nil {
		m.executors = make(map[*Provider]string)
	}
	m.executors[p] = executor
	m.mu.Unlock()
}

// Ensure checks if model is already tracked as loaded; if not, it runs load(ctx)
// without holding the mutex and updates the tracked model only if the epoch did
// not advance concurrently (e.g. via Forget or Mark).
func (m *LoadedModel) Ensure(ctx context.Context, model string, load func(context.Context) error) (switched bool, err error) {
	if m == nil || model == "" {
		return false, nil
	}
	m.mu.Lock()
	prev := m.model
	gen := m.epoch
	m.mu.Unlock()

	if prev == model {
		return false, nil
	}
	if err := load(ctx); err != nil {
		return false, err
	}

	m.mu.Lock()
	if m.epoch == gen {
		m.model = model
		m.epoch++
	}
	m.mu.Unlock()
	return true, nil
}

// Mark records model as currently loaded and advances the epoch. Nil-safe.
func (m *LoadedModel) Mark(model string) {
	if m == nil || model == "" {
		return
	}
	m.mu.Lock()
	m.model = model
	m.epoch++
	m.mu.Unlock()
}

// Forget clears the tracked loaded model and advances the epoch so the next
// call will pre-load. Nil-safe.
func (m *LoadedModel) Forget() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.model = ""
	m.epoch++
	m.mu.Unlock()
}

func (m *LoadedModel) logSnapshot(p *Provider) (previous string, log logger.Logger, host, executor string) {
	m.mu.Lock()
	previous = m.model
	log = m.log
	host = m.host
	executor = m.executors[p]
	m.mu.Unlock()
	return previous, log, host, executor
}

// EnsureLoaded acquires an inference turn and ensures the provider's model is
// loaded on the shared Ollama host.
func (p *Provider) EnsureLoaded(ctx context.Context) error {
	if p == nil || p.loaded == nil {
		return nil
	}
	release, err := p.limiter.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("ollama ensure loaded not sent: %w", err)
	}
	defer release()
	return p.ensureLoadedHeld(ctx)
}

func (p *Provider) ensureLoadedHeld(ctx context.Context) error {
	if p.loaded == nil {
		return nil
	}
	previous, log, host, executor := p.loaded.logSnapshot(p)
	var call llm.ModelCall
	switched, err := p.loaded.Ensure(ctx, p.model, func(ctx context.Context) error {
		var loadErr error
		call, loadErr = p.loadHeld(ctx)
		return loadErr
	})
	if err != nil {
		if log != nil {
			log.Warn("carga previa fallida",
				"host", host,
				"executor", executor,
				"model", p.model,
				"previous", previous,
				"error", err.Error(),
			)
		}
		return err
	}
	if switched && log != nil {
		log.Info("modelo cargado",
			"host", host,
			"executor", executor,
			"model", p.model,
			"previous", previous,
			"load_duration_ms", call.LoadDuration.Milliseconds(),
			"wall_ms", call.Wall.Milliseconds(),
		)
	}
	return nil
}
