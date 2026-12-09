package ollama

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
)

type spyKicker struct {
	kicks atomic.Int32
	next  ReadinessKicker
}

func (s *spyKicker) Kick() {
	s.kicks.Add(1)
	if s.next != nil {
		s.next.Kick()
	}
}

func TestGenerate_TransportErrorKicks(t *testing.T) {
	srv := httptest.NewServer(http.NewServeMux())
	url := srv.URL
	srv.Close()

	kicker := &spyKicker{}
	p := New(Config{BaseURL: url, Model: "m", Readiness: kicker})
	if _, err := p.ReviewAnswer(context.Background(), llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"}); err == nil {
		t.Fatal("se esperaba error contra puerto cerrado")
	}
	if got := kicker.kicks.Load(); got != 1 {
		t.Fatalf("se esperaba 1 Kick por error de transporte, hubo %d", got)
	}

	// Un contexto cancelado antes de llamar no debe adelantar la sonda.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"}); err == nil {
		t.Fatal("se esperaba error con contexto cancelado")
	}
	if got := kicker.kicks.Load(); got != 1 {
		t.Fatalf("un contexto cancelado no debe disparar Kick, hubo %d", got)
	}
}

func TestGenerate_StatusErrorDoesNotKick(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	}))
	defer srv.Close()

	kicker := &spyKicker{}
	p := New(Config{BaseURL: srv.URL, Model: "m", Readiness: kicker})
	if _, err := p.ReviewAnswer(context.Background(), llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"}); err == nil {
		t.Fatal("se esperaba error por status 500")
	}
	if got := kicker.kicks.Load(); got != 0 {
		t.Fatalf("un error de estado HTTP no debe disparar Kick, hubo %d", got)
	}
}

type noopTicker struct {
	ch chan time.Time
}

func (t *noopTicker) C() <-chan time.Time { return t.ch }
func (t *noopTicker) Stop()               {}

func TestGenerate_SlowCallNeverPauses(t *testing.T) {
	unblock := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"version":"0.34.4"}`))
			return
		}
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(unblock)

	baseProbe := readiness.NewVersionProbe([]string{srv.URL}, 500*time.Millisecond)
	probeDone := make(chan struct{}, 8)
	states := make(chan bool, 8)
	gate := readiness.NewGate(readiness.GateConfig{
		Probe: func(ctx context.Context) error {
			err := baseProbe(ctx)
			probeDone <- struct{}{}
			return err
		},
		Interval:        time.Hour,
		FailuresToPause: 1,
		OnStateChange:   func(paused bool) { states <- paused },
		NewTicker:       func(time.Duration) readiness.Ticker { return &noopTicker{ch: make(chan time.Time)} },
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := gate.Start(ctx)
	defer func() {
		cancel()
		<-done
	}()

	// Esperar la sonda inicial que abre la puerta.
	select {
	case <-probeDone:
	case <-time.After(testGuard):
		t.Fatal("la sonda inicial no corrió")
	}
	select {
	case paused := <-states:
		if paused {
			t.Fatal("la puerta debía abrir en el arranque")
		}
	case <-time.After(testGuard):
		t.Fatal("la puerta no abrió")
	}

	kicker := &spyKicker{next: gate}
	p := New(Config{
		BaseURL:   srv.URL,
		Model:     "m",
		Timeout:   50 * time.Millisecond,
		Readiness: kicker,
	})

	if _, err := p.ReviewAnswer(context.Background(), llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"}); err == nil {
		t.Fatal("se esperaba error por timeout del cliente")
	}
	if got := kicker.kicks.Load(); got != 1 {
		t.Fatalf("el timeout de cliente debía disparar 1 Kick, hubo %d", got)
	}

	// Esperar la sonda disparada por Kick y verificar que la puerta sigue abierta.
	select {
	case <-probeDone:
	case <-time.After(testGuard):
		t.Fatal("Kick no ejecutó la sonda")
	}
	if !gate.IsOpen() {
		t.Fatal("una llamada lenta no debe cerrar la puerta si /api/version responde")
	}
}

func TestPreload_TransportErrorKicksReadiness(t *testing.T) {
	closed := httptest.NewServer(nil)
	closed.Close()

	kicker := &spyKicker{}
	p := New(Config{BaseURL: closed.URL, Model: "m", Loaded: NewLoadedModel(), Readiness: kicker})
	if err := p.EnsureLoaded(context.Background()); err == nil {
		t.Fatal("se esperaba error contra puerto cerrado")
	}
	if got := kicker.kicks.Load(); got != 1 {
		t.Fatalf("se esperaba 1 Kick por error de transporte en precarga, hubo %d", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.EnsureLoaded(ctx); err == nil {
		t.Fatal("se esperaba error con contexto cancelado")
	}
	if got := kicker.kicks.Load(); got != 1 {
		t.Fatalf("un contexto cancelado no debe disparar Kick en precarga, hubo %d", got)
	}
}
