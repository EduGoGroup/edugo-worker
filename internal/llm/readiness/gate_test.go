package readiness

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
)

// testGuard acota cualquier espera en pruebas para evitar bloqueos infinitos.
const testGuard = 5 * time.Second

type fakeTicker struct {
	ch chan time.Time
}

func newFakeTicker() *fakeTicker {
	return &fakeTicker{ch: make(chan time.Time)}
}

func (t *fakeTicker) C() <-chan time.Time { return t.ch }
func (t *fakeTicker) Stop()               {}

type logEntry struct {
	level string
	msg   string
}

type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

func (l *recordingLogger) record(level, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, logEntry{level: level, msg: msg})
}

func (l *recordingLogger) count(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.entries {
		if e.msg == msg {
			n++
		}
	}
	return n
}

func (l *recordingLogger) Debug(msg string, _ ...interface{}) { l.record("debug", msg) }
func (l *recordingLogger) Info(msg string, _ ...interface{})  { l.record("info", msg) }
func (l *recordingLogger) Warn(msg string, _ ...interface{})  { l.record("warn", msg) }
func (l *recordingLogger) Error(msg string, _ ...interface{}) { l.record("error", msg) }
func (l *recordingLogger) Fatal(msg string, _ ...interface{}) { l.record("fatal", msg) }
func (l *recordingLogger) Sync() error                        { return nil }
func (l *recordingLogger) With(...interface{}) logger.Logger  { return l }

func waitState(t *testing.T, ch <-chan bool, want bool) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("estado inesperado: got paused=%v, want paused=%v", got, want)
		}
	case <-time.After(testGuard):
		t.Fatalf("tiempo agotado esperando transición a paused=%v", want)
	}
}

func sendResult(t *testing.T, results chan<- error, err error) {
	t.Helper()
	select {
	case results <- err:
	case <-time.After(testGuard):
		t.Fatal("tiempo agotado entregando resultado de sonda")
	}
}

func sendTick(t *testing.T, ticker *fakeTicker) {
	t.Helper()
	select {
	case ticker.ch <- time.Now():
	case <-time.After(testGuard):
		t.Fatal("tiempo agotado enviando tic al reloj")
	}
}

func TestGate_ClosedUntilFirstOK(t *testing.T) {
	ticker := newFakeTicker()
	results := make(chan error)
	states := make(chan bool, 8)

	g := NewGate(GateConfig{
		Probe:           func(context.Context) error { return <-results },
		Interval:        5 * time.Second,
		FailuresToPause: 2,
		OnStateChange:   func(paused bool) { states <- paused },
		NewTicker:       func(time.Duration) Ticker { return ticker },
	})

	if g.IsOpen() {
		t.Fatal("la puerta debe arrancar cerrada antes de iniciar")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := g.Start(ctx)

	// Primera sonda falla: la puerta sigue cerrada.
	sendResult(t, results, errors.New("ollama abajo"))
	sendTick(t, ticker)
	if g.IsOpen() {
		t.Fatal("la puerta no debe abrir tras una sonda fallida")
	}

	// Segunda sonda responde bien: la puerta se abre.
	sendResult(t, results, nil)
	waitState(t, states, false)
	if !g.IsOpen() {
		t.Fatal("la puerta debe abrir tras la primera sonda exitosa")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(testGuard):
		t.Fatal("Start no terminó al cancelar el contexto")
	}
}

func TestGate_ClosesAfterNFailures(t *testing.T) {
	ticker := newFakeTicker()
	results := make(chan error)
	states := make(chan bool, 8)

	g := NewGate(GateConfig{
		Probe:           func(context.Context) error { return <-results },
		Interval:        5 * time.Second,
		FailuresToPause: 2,
		OnStateChange:   func(paused bool) { states <- paused },
		NewTicker:       func(time.Duration) Ticker { return ticker },
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := g.Start(ctx)

	// Sonda inicial exitosa -> puerta abierta.
	sendResult(t, results, nil)
	waitState(t, states, false)

	// Un fallo aislado no cierra la puerta; el siguiente tic confirma el estado.
	sendTick(t, ticker)
	sendResult(t, results, errors.New("fallo 1"))
	sendTick(t, ticker)
	if !g.IsOpen() {
		t.Fatal("un solo fallo no debe cerrar la puerta cuando failures_to_pause=2")
	}

	// Un éxito reinicia el contador de fallos consecutivos.
	sendResult(t, results, nil)
	sendTick(t, ticker)
	if !g.IsOpen() {
		t.Fatal("la puerta debe seguir abierta tras recuperarse antes del umbral")
	}

	// Dos fallos seguidos sí cierran la puerta.
	sendResult(t, results, errors.New("fallo 1"))
	sendTick(t, ticker)
	if !g.IsOpen() {
		t.Fatal("la puerta debe seguir abierta tras el primer fallo de la nueva racha")
	}
	sendResult(t, results, errors.New("fallo 2"))
	waitState(t, states, true)
	if g.IsOpen() {
		t.Fatal("la puerta debía cerrarse tras 2 fallos seguidos")
	}

	cancel()
	<-done
}

func TestGate_OneOKReopens(t *testing.T) {
	ticker := newFakeTicker()
	results := make(chan error)
	states := make(chan bool, 8)
	reopened := make(chan struct{}, 4)

	g := NewGate(GateConfig{
		Probe:           func(context.Context) error { return <-results },
		Interval:        5 * time.Second,
		FailuresToPause: 2,
		OnStateChange:   func(paused bool) { states <- paused },
		OnReopen:        func() { reopened <- struct{}{} },
		NewTicker:       func(time.Duration) Ticker { return ticker },
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := g.Start(ctx)

	// Abrir inicialmente, luego cerrar con 2 fallos.
	sendResult(t, results, nil)
	waitState(t, states, false)

	sendTick(t, ticker)
	sendResult(t, results, errors.New("fallo 1"))
	sendTick(t, ticker)
	sendResult(t, results, errors.New("fallo 2"))
	waitState(t, states, true)

	// Una sola sonda buena reabre de inmediato y dispara OnReopen.
	sendTick(t, ticker)
	sendResult(t, results, nil)
	waitState(t, states, false)
	if !g.IsOpen() {
		t.Fatal("una sonda exitosa debe reabrir la puerta")
	}
	select {
	case <-reopened:
	case <-time.After(testGuard):
		t.Fatal("no se invocó OnReopen al reabrir la puerta")
	}

	cancel()
	<-done
}

func TestGate_WaitReleasesOnOpen(t *testing.T) {
	g := NewGate(GateConfig{FailuresToPause: 2})
	if g.IsOpen() {
		t.Fatal("la puerta nueva debe iniciar cerrada")
	}

	started := make(chan struct{}, 2)
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			started <- struct{}{}
			errs <- g.Wait(context.Background())
		}()
	}

	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(testGuard):
			t.Fatal("tiempo agotado esperando arranque de Wait")
		}
	}

	// Con la puerta cerrada, Wait debe bloquear hasta que el contexto expire o la puerta abra.
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer probeCancel()
	if err := g.Wait(probeCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait sobre puerta cerrada debía esperar hasta vencer el contexto, llegó %v", err)
	}

	select {
	case err := <-errs:
		t.Fatalf("Wait no debe retornar con la puerta cerrada: %v", err)
	default:
	}

	g.Open()
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("Wait devolvió error al abrir: %v", err)
			}
		case <-time.After(testGuard):
			t.Fatal("Wait no liberó al abrir la puerta")
		}
	}

	if err := g.Wait(context.Background()); err != nil {
		t.Fatalf("Wait sobre puerta abierta devolvió error: %v", err)
	}

	g.Close()
	if g.IsOpen() {
		t.Fatal("Close debe cerrar la puerta")
	}
}

type waitHookContext struct {
	context.Context
	once       sync.Once
	inSelectCh chan struct{}
}

func (c *waitHookContext) Done() <-chan struct{} {
	ch := c.Context.Done()
	c.once.Do(func() {
		close(c.inSelectCh)
	})
	return ch
}

func TestGate_CancelledWaiterLeaves(t *testing.T) {
	g := NewGate(GateConfig{FailuresToPause: 2})

	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &waitHookContext{
		Context:    baseCtx,
		inSelectCh: make(chan struct{}),
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- g.Wait(ctx)
	}()

	// Esperar a que Wait supere la guarda inicial de ctx.Err() y evalúe ctx.Done() dentro del select.
	select {
	case <-ctx.inSelectCh:
	case err := <-errCh:
		t.Fatalf("Wait retornó antes de cancelar el contexto: %v", err)
	case <-time.After(testGuard):
		t.Fatal("Wait no entró al select sobre ctx.Done()")
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("se esperaba context.Canceled, llegó %v", err)
		}
	case <-time.After(testGuard):
		t.Fatal("Wait no salió al cancelar el contexto")
	}

	// Contexto ya cancelado sobre puerta cerrada retorna de inmediato.
	if err := g.Wait(baseCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("contexto ya cancelado: se esperaba context.Canceled, llegó %v", err)
	}
}

func TestGate_KickProbesNow(t *testing.T) {
	ticker := newFakeTicker()
	probed := make(chan struct{}, 8)
	results := make(chan error)
	states := make(chan bool, 8)

	g := NewGate(GateConfig{
		Probe: func(context.Context) error {
			err := <-results
			probed <- struct{}{}
			return err
		},
		Interval:        time.Hour,
		FailuresToPause: 2,
		OnStateChange:   func(paused bool) { states <- paused },
		NewTicker:       func(time.Duration) Ticker { return ticker },
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := g.Start(ctx)

	// Consumir sonda inicial.
	sendResult(t, results, nil)
	select {
	case <-probed:
	case <-time.After(testGuard):
		t.Fatal("no corrió la sonda inicial")
	}
	waitState(t, states, false)

	// Kick debe disparar una sonda inmediata sin enviar tic del reloj.
	g.Kick()
	sendResult(t, results, nil)
	select {
	case <-probed:
	case <-time.After(testGuard):
		t.Fatal("Kick no disparó la sonda de inmediato")
	}

	cancel()
	<-done
}

func TestGate_LogsOnlyOnChange(t *testing.T) {
	ticker := newFakeTicker()
	results := make(chan error)
	states := make(chan bool, 16)
	log := &recordingLogger{}

	g := NewGate(GateConfig{
		Probe:           func(context.Context) error { return <-results },
		Interval:        5 * time.Second,
		FailuresToPause: 2,
		Logger:          log,
		OnStateChange:   func(paused bool) { states <- paused },
		NewTicker:       func(time.Duration) Ticker { return ticker },
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := g.Start(ctx)

	// Arranque sano y 4 sondas buenas seguidas.
	sendResult(t, results, nil)
	waitState(t, states, false)
	for i := 0; i < 4; i++ {
		sendTick(t, ticker)
		sendResult(t, results, nil)
	}

	// 2 fallos seguidos -> pausa (1 log de pausa).
	sendTick(t, ticker)
	sendResult(t, results, errors.New("down 1"))
	sendTick(t, ticker)
	sendResult(t, results, errors.New("down 2"))
	waitState(t, states, true)

	// 4 fallos más estando cerrada -> sin logs extra.
	for i := 0; i < 4; i++ {
		sendTick(t, ticker)
		sendResult(t, results, errors.New("still down"))
	}

	// 1 éxito -> reabre (1 log de reanudación) y 3 éxitos más -> sin logs extra.
	sendTick(t, ticker)
	sendResult(t, results, nil)
	waitState(t, states, false)
	for i := 0; i < 3; i++ {
		sendTick(t, ticker)
		sendResult(t, results, nil)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(testGuard):
		t.Fatal("Start no terminó tras cancelar")
	}

	if got := log.count(PausedLogMessage); got != 1 {
		t.Fatalf("se esperaba 1 log de pausa, hubo %d", got)
	}
	// Primera apertura al arrancar + reapertura tras la pausa = 2 cambios a abierto en 15 sondas.
	if got := log.count(ResumedLogMessage); got != 2 {
		t.Fatalf("se esperaban 2 logs de reanudación (apertura inicial + reapertura), hubo %d", got)
	}
}
