// Package readiness mantiene la puerta delante de la inferencia local (AR-MINT.4):
// mientras Ollama no responde a la sonda barata (/api/version), los llamadores esperan
// sin abrir peticiones ni gastar reintentos.
package readiness

import (
	"context"
	"sync"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
)

// Líneas de log estables de la puerta local (el arnés CA-MINT.8 las busca por texto).
const (
	PausedLogMessage  = "inferencia local pausada: Ollama no responde"
	ResumedLogMessage = "inferencia local reanudada: Ollama responde"
)

const (
	defaultInterval        = 5 * time.Second
	defaultFailuresToPause = 2
)

// ProbeFunc comprueba si el backend local responde. Un nil abre la puerta; un error cuenta
// hacia el umbral de pausa.
type ProbeFunc func(ctx context.Context) error

// Ticker abstrae el reloj periódico de la puerta para poder inyectarlo en pruebas.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

type realTicker struct{ t *time.Ticker }

func (r realTicker) C() <-chan time.Time { return r.t.C }
func (r realTicker) Stop()               { r.t.Stop() }

func newRealTicker(d time.Duration) Ticker { return realTicker{t: time.NewTicker(d)} }

type nopLogger struct{}

func (nopLogger) Debug(string, ...interface{})        {}
func (nopLogger) Info(string, ...interface{})         {}
func (nopLogger) Warn(string, ...interface{})         {}
func (nopLogger) Error(string, ...interface{})        {}
func (nopLogger) Fatal(string, ...interface{})        {}
func (nopLogger) Sync() error                         { return nil }
func (l nopLogger) With(...interface{}) logger.Logger { return l }

// GateConfig configura una Gate de disponibilidad local.
type GateConfig struct {
	Probe           ProbeFunc
	Interval        time.Duration
	FailuresToPause int
	Logger          logger.Logger
	// OnStateChange se invoca solo cuando cambia el estado anunciado (paused=true/false).
	OnStateChange func(paused bool)
	// OnReopen se invoca (sin bloquear el bucle) al reabrir tras una pausa previa.
	OnReopen  func()
	NewTicker func(time.Duration) Ticker
}

// Gate bloquea las llamadas locales mientras Ollama está caído y las libera cuando vuelve.
// Arranca cerrada hasta la primera sonda exitosa. Un *Gate nil equivale a puerta abierta.
type Gate struct {
	probe           ProbeFunc
	interval        time.Duration
	failuresToPause int
	logger          logger.Logger
	onStateChange   func(paused bool)
	onReopen        func()
	newTicker       func(time.Duration) Ticker

	kickCh chan struct{}

	mu                  sync.Mutex
	open                bool
	openCh              chan struct{}
	consecutiveFailures int
	pausedAnnounced     bool
	hasOpenedOnce       bool
}

// NewGate construye una puerta inicialmente cerrada con los valores configurados.
func NewGate(cfg GateConfig) *Gate {
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultInterval
	}
	failuresToPause := cfg.FailuresToPause
	if failuresToPause < 1 {
		failuresToPause = defaultFailuresToPause
	}
	log := cfg.Logger
	if log == nil {
		log = nopLogger{}
	}
	newTicker := cfg.NewTicker
	if newTicker == nil {
		newTicker = newRealTicker
	}
	return &Gate{
		probe:           cfg.Probe,
		interval:        interval,
		failuresToPause: failuresToPause,
		logger:          log,
		onStateChange:   cfg.OnStateChange,
		onReopen:        cfg.OnReopen,
		newTicker:       newTicker,
		kickCh:          make(chan struct{}, 1),
		openCh:          make(chan struct{}),
	}
}

// Start inicia el bucle de sondeo en su propia goroutine (hace una primera sonda
// inmediata) y devuelve un canal que se cierra al terminar tras cancelar ctx.
func (g *Gate) Start(ctx context.Context) <-chan struct{} {
	ticker := g.newTicker(g.interval)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer ticker.Stop()
		if g.probe != nil {
			g.runProbe(ctx)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C():
				if g.probe != nil {
					g.runProbe(ctx)
				}
			case <-g.kickCh:
				if g.probe != nil {
					g.runProbe(ctx)
				}
			}
		}
	}()
	return done
}

// Wait espera a que la puerta esté abierta o a que ctx se cancele.
func (g *Gate) Wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	open := g.open
	ch := g.openCh
	g.mu.Unlock()
	if open {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Open abre la puerta y despierta a quienes estén esperando.
func (g *Gate) Open() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.consecutiveFailures = 0
	g.pausedAnnounced = false
	if !g.open {
		g.open = true
		close(g.openCh)
	}
}

// Close cierra la puerta para nuevos llamadores.
func (g *Gate) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open {
		g.open = false
		g.openCh = make(chan struct{})
	}
}

// Kick solicita una sonda inmediata sin esperar al próximo tic; nunca bloquea ni cierra
// la puerta por sí sola.
func (g *Gate) Kick() {
	if g == nil {
		return
	}
	select {
	case g.kickCh <- struct{}{}:
	default:
	}
}

// IsOpen informa si la puerta está actualmente abierta.
func (g *Gate) IsOpen() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.open
}

func (g *Gate) runProbe(ctx context.Context) {
	err := g.probe(ctx)
	if ctx.Err() != nil {
		return
	}
	if err == nil {
		g.recordSuccess()
		return
	}
	g.recordFailure(err)
}

func (g *Gate) recordSuccess() {
	g.mu.Lock()
	g.consecutiveFailures = 0
	wasOpen := g.open
	wasReopen := !wasOpen && g.hasOpenedOnce
	if !wasOpen {
		g.open = true
		g.pausedAnnounced = false
		g.hasOpenedOnce = true
		close(g.openCh)
	}
	g.mu.Unlock()

	if !wasOpen {
		g.logger.Info(ResumedLogMessage)
		if g.onStateChange != nil {
			g.onStateChange(false)
		}
		if wasReopen && g.onReopen != nil {
			go g.onReopen()
		}
	}
}

func (g *Gate) recordFailure(err error) {
	g.mu.Lock()
	g.consecutiveFailures++
	failures := g.consecutiveFailures
	shouldAnnounce := failures >= g.failuresToPause && !g.pausedAnnounced
	if shouldAnnounce {
		g.pausedAnnounced = true
		if g.open {
			g.open = false
			g.openCh = make(chan struct{})
		}
	}
	g.mu.Unlock()

	if shouldAnnounce {
		g.logger.Warn(PausedLogMessage, "failures", failures, "error", err.Error())
		if g.onStateChange != nil {
			g.onStateChange(true)
		}
	}
}
