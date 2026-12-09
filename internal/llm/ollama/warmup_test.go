package ollama

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
)

// loadAnswer is what Ollama answers to a load request: no text, done_reason "load".
const loadAnswer = `{"model":"m","created_at":"2026-12-05T00:00:00Z","response":"","done":true,` +
	`"done_reason":"load","total_duration":2100000000,"load_duration":2000000000}`

func TestWarmup_SendsLoadRequest(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(loadAnswer))
	}))
	defer srv.Close()

	var records []llm.ModelCall
	p := New(Config{BaseURL: srv.URL, Model: "m", KeepAlive: 30 * time.Minute,
		OnCall: func(c llm.ModelCall) { records = append(records, c) }})
	call, err := p.Warmup(context.Background())
	if err != nil {
		t.Fatalf("warmup: %v", err)
	}

	const want = `{"model":"m","prompt":"","stream":false,"keep_alive":"30m0s"}`
	if len(bodies) != 1 || bodies[0] != want || paths[0] != "POST /api/generate" {
		t.Fatalf("expected one POST /api/generate with %s, got %v %v", want, paths, bodies)
	}
	if len(records) != 1 {
		t.Fatalf("expected one record, got %d", len(records))
	}
	rec := records[0]
	if rec.Kind != llm.CallWarmup || rec.DoneReason != "load" || rec.LoadDuration != 2*time.Second ||
		rec.TotalDuration != 2100*time.Millisecond || rec.Status != http.StatusOK || rec.Model != "m" {
		t.Errorf("unexpected record: %+v", rec)
	}
	if call.Kind != llm.CallWarmup || call.LoadDuration != 2*time.Second || call.DoneReason != "load" {
		t.Errorf("Warmup must return its record, got %+v", call)
	}
}

func TestWarmup_TakesLocalTurn(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(loadAnswer))
	}))
	defer srv.Close()

	limiter := inferencecap.New("local", 1, nil)
	p := New(Config{BaseURL: srv.URL, Model: "m", KeepAlive: 30 * time.Minute, Limiter: limiter})

	t.Run("waits for the turn", func(t *testing.T) {
		release, err := limiter.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := p.Warmup(context.Background())
			done <- err
		}()
		time.Sleep(100 * time.Millisecond)
		if n := requests.Load(); n != 0 {
			t.Fatalf("the server got %d requests while the turn was held", n)
		}
		release()
		if err := <-done; err != nil {
			t.Fatalf("warmup after the turn: %v", err)
		}
		if n := requests.Load(); n != 1 {
			t.Fatalf("expected 1 request after releasing, got %d", n)
		}
	})

	t.Run("cancelled in the queue sends nothing", func(t *testing.T) {
		requests.Store(0)
		release, err := limiter.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		var records int
		q := New(Config{BaseURL: srv.URL, Model: "m", KeepAlive: 30 * time.Minute, Limiter: limiter,
			OnCall: func(llm.ModelCall) { records++ }})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err = q.Warmup(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected a context error, got %v", err)
		}
		if n := requests.Load(); n != 0 || records != 0 {
			t.Fatalf("expected no request and no record, got %d requests and %d records", n, records)
		}
	})
}

func TestWarmup_FailuresAreTyped(t *testing.T) {
	answer := func(status int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}
	notInstalled := answer(http.StatusNotFound, `{"error":"model \"m\" not found, try pulling it first"}`)
	defer notInstalled.Close()
	broken := answer(http.StatusInternalServerError, `{"error":"llama runner process has terminated"}`)
	defer broken.Close()
	notLoaded := answer(http.StatusOK, `{"model":"m","response":"hola","done":true,"done_reason":"stop"}`)
	defer notLoaded.Close()

	// A port that refuses: listen, take the address and close.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + ln.Addr().String()
	_ = ln.Close()

	cases := []struct {
		name, url, text string
	}{
		{"404 model not installed", notInstalled.URL, "not found, try pulling it first"},
		{"500", broken.URL, "llama runner process has terminated"},
		{"connection refused", refused, "connect"},
		{"200 without load", notLoaded.URL, `done_reason "stop"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := New(Config{BaseURL: c.url, Model: "m", KeepAlive: 30 * time.Minute})
			_, err := p.Warmup(context.Background())
			if !errors.Is(err, ErrWarmup) {
				t.Fatalf("expected ErrWarmup, got %v", err)
			}
			if !strings.Contains(err.Error(), c.text) {
				t.Errorf("the error lost its text %q: %v", c.text, err)
			}
		})
	}
}

func TestWarmup_MarksLoadedAndKicksReadiness(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(loadAnswer))
	}))
	defer srv.Close()

	loaded := NewLoadedModel()
	kicker := &spyKicker{}
	p := New(Config{BaseURL: srv.URL, Model: "m", Loaded: loaded, Readiness: kicker})

	fail.Store(true)
	if _, err := p.Warmup(context.Background()); err == nil {
		t.Fatal("expected Warmup error on 500")
	}
	if kicker.kicks.Load() != 0 {
		t.Fatalf("500 warmup must not kick readiness, got %d", kicker.kicks.Load())
	}

	fail.Store(false)
	if _, err := p.Warmup(context.Background()); err != nil {
		t.Fatalf("Warmup: %v", err)
	}
	// Model was marked by Warmup, so EnsureLoaded must not send another request.
	fail.Store(true)
	if err := p.EnsureLoaded(context.Background()); err != nil {
		t.Fatalf("expected EnsureLoaded no-op after Warmup marked model, got %v", err)
	}

	closed := httptest.NewServer(nil)
	closed.Close()
	pClosed := New(Config{BaseURL: closed.URL, Model: "m", Readiness: kicker})
	if _, err := pClosed.Warmup(context.Background()); err == nil {
		t.Fatal("expected error against closed port")
	}
	if kicker.kicks.Load() != 1 {
		t.Fatalf("expected 1 kick on transport error, got %d", kicker.kicks.Load())
	}
}
