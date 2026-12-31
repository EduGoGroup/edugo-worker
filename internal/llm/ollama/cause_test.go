package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
)

func TestOllamaCause_Classification(t *testing.T) {
	t.Run("calidad", func(t *testing.T) {
		tr := NewTranslator(nil, nil)
		cases := []struct {
			name string
			err  error
		}{
			{name: "ErrLLMQuality", err: fmt.Errorf("%w: json inválido", llm.ErrLLMQuality)},
			{name: "ErrRepeatLimit", err: fmt.Errorf("%w: ollama returned status 500: token repeat limit reached", ErrRepeatLimit)},
			{name: "ErrOutputCapped", err: ErrOutputCapped},
			{name: "embed vector count mismatch", err: errors.New("ollama embed returned 2 vectors for 3 texts")},
		}
		for _, tc := range cases {
			if got := tr.Cause(context.Background(), tc.err); got != flow.CauseQuality {
				t.Errorf("%s: se esperaba %q, salió %q (err=%v)", tc.name, flow.CauseQuality, got, tc.err)
			}
		}
	})

	t.Run("timeout con sonda viva recibe contexto no expirado", func(t *testing.T) {
		var probeCalled atomic.Int32
		var probeCtxErr error
		var hasDeadline bool

		tr := NewTranslator(func(ctx context.Context) error {
			probeCalled.Add(1)
			probeCtxErr = ctx.Err()
			_, hasDeadline = ctx.Deadline()
			return nil
		}, nil)

		expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		if expiredCtx.Err() != context.DeadlineExceeded {
			t.Fatalf("precondición: se esperaba contexto expirado, hubo %v", expiredCtx.Err())
		}

		got := tr.Cause(expiredCtx, fmt.Errorf("ollama request failed: %w", context.DeadlineExceeded))
		if got != flow.CauseTime {
			t.Fatalf("se esperaba %q, salió %q", flow.CauseTime, got)
		}
		if probeCalled.Load() != 1 {
			t.Fatalf("se esperaba 1 llamada a la sonda, hubo %d", probeCalled.Load())
		}
		if probeCtxErr != nil {
			t.Fatalf("la sonda recibió un contexto ya expirado/cancelado: %v", probeCtxErr)
		}
		if !hasDeadline {
			t.Fatal("la sonda debía recibir un contexto con deadline propio")
		}
	})

	t.Run("timeout sin sonda es CauseTime", func(t *testing.T) {
		tr := NewTranslator(nil, nil)
		if got := tr.Cause(context.Background(), context.DeadlineExceeded); got != flow.CauseTime {
			t.Fatalf("se esperaba %q, salió %q", flow.CauseTime, got)
		}
	})

	t.Run("timeout con sonda fallida es CauseService", func(t *testing.T) {
		var probeCalled atomic.Int32
		tr := NewTranslator(func(context.Context) error {
			probeCalled.Add(1)
			return errors.New("connection refused")
		}, nil)

		if got := tr.Cause(context.Background(), context.DeadlineExceeded); got != flow.CauseService {
			t.Fatalf("se esperaba %q, salió %q", flow.CauseService, got)
		}
		if probeCalled.Load() != 1 {
			t.Fatalf("se esperaba 1 llamada a la sonda, hubo %d", probeCalled.Load())
		}
	})

	t.Run("connection refused con Provider real es CauseService", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := srv.URL
		srv.Close()

		p := New(Config{BaseURL: closedURL, Model: "m"})
		_, err := p.ReviewAnswer(context.Background(), llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"})
		if err == nil {
			t.Fatal("se esperaba error contra servidor cerrado")
		}
		tr := NewTranslator(nil, p)
		if got := tr.Cause(context.Background(), err); got != flow.CauseService {
			t.Fatalf("se esperaba %q, salió %q (err=%v)", flow.CauseService, got, err)
		}
	})

	t.Run("corte a mitad de respuesta (UnexpectedEOF) con Provider real es CauseService", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"res`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer srv.Close()

		p := New(Config{BaseURL: srv.URL, Model: "m"})
		_, err := p.ReviewAnswer(context.Background(), llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("se esperaba io.ErrUnexpectedEOF, salió: %v", err)
		}
		tr := NewTranslator(nil, p)
		if got := tr.Cause(context.Background(), err); got != flow.CauseService {
			t.Fatalf("se esperaba %q, salió %q (err=%v)", flow.CauseService, got, err)
		}
	})

	t.Run("errores de transporte varios", func(t *testing.T) {
		tr := NewTranslator(nil, nil)
		for _, err := range []error{io.EOF, syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EPIPE} {
			if got := tr.Cause(context.Background(), err); got != flow.CauseService {
				t.Errorf("%v: se esperaba %q, salió %q", err, flow.CauseService, got)
			}
		}
	})

	t.Run("HTTP status 5xx y 408/429 son CauseService", func(t *testing.T) {
		tr := NewTranslator(nil, nil)
		cases := []error{
			errors.New("ollama returned status 500: internal error"),
			errors.New("ollama returned status 503: service unavailable"),
			errors.New("ollama embed returned status 503: unavailable"),
			errors.New("ollama returned status 429: too many requests"),
			errors.New("ollama returned status 408: request timeout"),
		}
		for _, err := range cases {
			if got := tr.Cause(context.Background(), err); got != flow.CauseService {
				t.Errorf("%v: se esperaba %q, salió %q", err, flow.CauseService, got)
			}
		}
	})

	t.Run("HTTP status 4xx son CauseData", func(t *testing.T) {
		tr := NewTranslator(nil, nil)
		cases := []error{
			errors.New("ollama returned status 400: bad request"),
			errors.New("ollama embed returned status 404: model not found"),
		}
		for _, err := range cases {
			if got := tr.Cause(context.Background(), err); got != flow.CauseData {
				t.Errorf("%v: se esperaba %q, salió %q", err, flow.CauseData, got)
			}
		}
	})

	t.Run("error desconocido es CauseUnknown", func(t *testing.T) {
		tr := NewTranslator(nil, nil)
		if got := tr.Cause(context.Background(), errors.New("algo inesperado")); got != flow.CauseUnknown {
			t.Fatalf("se esperaba %q, salió %q", flow.CauseUnknown, got)
		}
	})

	t.Run("context.Canceled y nil devuelven cadena vacía sin invocar sonda", func(t *testing.T) {
		var probeCalled atomic.Int32
		tr := NewTranslator(func(context.Context) error {
			probeCalled.Add(1)
			return nil
		}, nil)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		if got := tr.Cause(canceledCtx, nil); got != "" {
			t.Fatalf("nil: se esperaba \"\", salió %q", got)
		}
		if got := tr.Cause(canceledCtx, fmt.Errorf("ollama request failed: %w", context.Canceled)); got != "" {
			t.Fatalf("context.Canceled: se esperaba \"\", salió %q", got)
		}
		if probeCalled.Load() != 0 {
			t.Fatalf("la sonda no debía invocarse en cancelación/nil, llamadas=%d", probeCalled.Load())
		}
	})
}

func TestOllamaCause_FourthTimeoutInARowIsService(t *testing.T) {
	runScenario := func(t *testing.T, timeoutsToService int, modes []string, want []flow.Cause) {
		t.Helper()
		var idx atomic.Int32
		done := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cur := int(idx.Add(1)) - 1
			mode := "hang"
			if cur < len(modes) {
				mode = modes[cur]
			}
			switch mode {
			case "hang":
				select {
				case <-r.Context().Done():
				case <-done:
				}
			case "200":
				_ = json.NewEncoder(w).Encode(generateResponse{
					Response: `{"verdict":"correct","score":1,"feedback":"ok"}`,
					Done:     true,
				})
			case "500":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("boom"))
			}
		}))
		// LIFO order: close done first to unblock handlers before srv.Close().
		defer srv.Close()
		defer close(done)

		// Only a call the server hangs on may run out of time: it gets a short deadline.
		// A call the server answers gets a generous one, so a slow machine cannot turn
		// its 200 or its 500 into a timeout.
		const hangDeadline, answerDeadline = 20 * time.Millisecond, 10 * time.Second
		p := New(Config{
			BaseURL:           srv.URL,
			Model:             "m",
			Timeout:           answerDeadline,
			TimeoutsToService: timeoutsToService,
		})
		tr := NewTranslator(func(context.Context) error { return nil }, p)

		for i, wantCause := range want {
			deadline := answerDeadline
			if modes[i] == "hang" {
				deadline = hangDeadline
			}
			tryCtx, cancel := context.WithTimeout(context.Background(), deadline)
			_, err := p.ReviewAnswer(tryCtx, llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"})
			cancel()

			if wantCause == "" {
				// Successful call (mode "200") resets the consecutive timeout counter.
				if err != nil {
					t.Fatalf("paso %d: se esperaba éxito, salió %v", i, err)
				}
				continue
			}
			if err == nil {
				t.Fatalf("paso %d: se esperaba error, salió nil", i)
			}
			if got := tr.Cause(tryCtx, err); got != wantCause {
				t.Fatalf("paso %d (TimedOutInARow=%d, limit=%d): se esperaba %q, salió %q (err=%v)",
					i, p.TimedOutInARow(), p.TimeoutsToService(), wantCause, got, err)
			}
		}
	}

	t.Run("4to timeout seguido es CauseService y respuesta HTTP resetea contador", func(t *testing.T) {
		runScenario(t, 4,
			[]string{"hang", "hang", "hang", "hang", "200", "hang", "500", "hang"},
			[]flow.Cause{
				flow.CauseTime,    // 1
				flow.CauseTime,    // 2
				flow.CauseTime,    // 3
				flow.CauseService, // 4
				"",                // 200 -> reset
				flow.CauseTime,    // 1 after 200
				flow.CauseService, // 500 -> reset and CauseService
				flow.CauseTime,    // 1 after 500
			},
		)
	})

	t.Run("TimeoutsToService 0 deshabilita umbral y sigue CauseTime", func(t *testing.T) {
		runScenario(t, 0,
			[]string{"hang", "hang", "hang", "hang", "hang"},
			[]flow.Cause{
				flow.CauseTime,
				flow.CauseTime,
				flow.CauseTime,
				flow.CauseTime,
				flow.CauseTime,
			},
		)
	})
}

func TestOllamaCause_NotSent(t *testing.T) {
	t.Run("limiter turn wait timeout classifies as CauseService without probing", func(t *testing.T) {
		lim := inferencecap.New("local", 1, nil)
		release, err := lim.Acquire(context.Background())
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer release()

		var probeCalled atomic.Int32
		p := New(Config{BaseURL: "http://127.0.0.1:1", Model: "m", Limiter: lim})
		tr := NewTranslator(func(context.Context) error {
			probeCalled.Add(1)
			return nil
		}, p)

		tryCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		_, err = p.ReviewAnswer(tryCtx, llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"})
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline exceeded not-sent error, got: %v", err)
		}
		if got := tr.Cause(tryCtx, err); got != flow.CauseService {
			t.Fatalf("Cause = %q, want %q (err=%v)", got, flow.CauseService, err)
		}
		if probeCalled.Load() != 0 {
			t.Fatalf("probe must not be called for not-sent errors, calls=%d", probeCalled.Load())
		}
		if p.TimedOutInARow() != 0 {
			t.Fatalf("TimedOutInARow = %d, want 0 when request was never sent", p.TimedOutInARow())
		}
	})

	t.Run("embed limiter turn wait timeout classifies as CauseService without probing", func(t *testing.T) {
		lim := inferencecap.New("local", 1, nil)
		release, err := lim.Acquire(context.Background())
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer release()

		var probeCalled atomic.Int32
		ep := NewEmbedder(EmbedConfig{BaseURL: "http://127.0.0.1:1", Model: "emb", Limiter: lim})
		tr := NewTranslator(func(context.Context) error {
			probeCalled.Add(1)
			return nil
		}, nil)

		tryCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		_, err = ep.Embed(tryCtx, []string{"hola"})
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline exceeded embed not-sent error, got: %v", err)
		}
		if got := tr.Cause(tryCtx, err); got != flow.CauseService {
			t.Fatalf("Cause = %q, want %q (err=%v)", got, flow.CauseService, err)
		}
		if probeCalled.Load() != 0 {
			t.Fatalf("probe must not be called for embed not-sent errors, calls=%d", probeCalled.Load())
		}
	})

	t.Run("closed readiness gate wait classifies as CauseService without probing", func(t *testing.T) {
		gate := readiness.NewGate(readiness.GateConfig{})
		lim := inferencecap.New("local", 1, nil).WithGate(gate)

		var probeCalled atomic.Int32
		p := New(Config{BaseURL: "http://127.0.0.1:1", Model: "m", Limiter: lim})
		tr := NewTranslator(func(context.Context) error {
			probeCalled.Add(1)
			return nil
		}, p)

		tryCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		_, err := p.ReviewAnswer(tryCtx, llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"})
		if err == nil {
			t.Fatal("expected error while readiness gate is closed")
		}
		if got := tr.Cause(tryCtx, err); got != flow.CauseService {
			t.Fatalf("Cause = %q, want %q (err=%v)", got, flow.CauseService, err)
		}

		// Non-timeout pre-send error with an active parent context also maps to CauseService.
		gatePausedErr := fmt.Errorf("ollama request not sent: waiting for local local readiness gate: %w", errors.New("local inference paused"))
		if got := tr.Cause(context.Background(), gatePausedErr); got != flow.CauseService {
			t.Fatalf("non-timeout not-sent Cause = %q, want %q", got, flow.CauseService)
		}
		if probeCalled.Load() != 0 {
			t.Fatalf("probe must not be called for gate not-sent errors, calls=%d", probeCalled.Load())
		}
	})

	t.Run("canceled context before send returns empty cause without probing", func(t *testing.T) {
		lim := inferencecap.New("local", 1, nil)
		release, err := lim.Acquire(context.Background())
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer release()

		var probeCalled atomic.Int32
		p := New(Config{BaseURL: "http://127.0.0.1:1", Model: "m", Limiter: lim})
		tr := NewTranslator(func(context.Context) error {
			probeCalled.Add(1)
			return nil
		}, p)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = p.ReviewAnswer(canceledCtx, llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled not-sent error, got: %v", err)
		}
		if got := tr.Cause(canceledCtx, err); got != "" {
			t.Fatalf("Cause = %q, want empty string for canceled not-sent (err=%v)", got, err)
		}
		if probeCalled.Load() != 0 {
			t.Fatalf("probe must not be called on cancellation, calls=%d", probeCalled.Load())
		}
	})
}
