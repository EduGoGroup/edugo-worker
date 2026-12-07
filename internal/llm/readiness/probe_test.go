package readiness

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbe_VersionOK(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"version":"0.34.4"}`))
	}))
	defer srv.Close()

	probe := NewVersionProbe([]string{srv.URL}, time.Second)
	if err := probe(context.Background()); err != nil {
		t.Fatalf("se esperaba sonda OK, llegó error: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/version" {
		t.Fatalf("petición inesperada: %s %s", gotMethod, gotPath)
	}
}

func TestProbe_RefusedIsDown(t *testing.T) {
	srv := httptest.NewServer(http.NewServeMux())
	url := srv.URL
	srv.Close()

	probe := NewVersionProbe([]string{url}, time.Second)
	if err := probe(context.Background()); err == nil {
		t.Fatal("un puerto cerrado debe reportar error en la sonda")
	}
}

func TestProbe_HangIsDownAfterTimeout(t *testing.T) {
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	probe := NewVersionProbe([]string{srv.URL}, 60*time.Millisecond)
	done := make(chan error, 1)
	go func() {
		done <- probe(context.Background())
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("un servidor colgado debe fallar al agotar el timeout de la sonda")
		}
	case <-time.After(testGuard):
		t.Fatal("la sonda no respetó el timeout contra el servidor colgado")
	}
}

func TestProbe_EveryHostMustAnswer(t *testing.T) {
	var hits1, hits2 atomic.Int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits1.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"version":"0.34.4"}`))
	}))
	defer srv1.Close()

	var status2 atomic.Int32
	status2.Store(http.StatusOK)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits2.Add(1)
		w.WriteHeader(int(status2.Load()))
	}))
	defer srv2.Close()

	// Ambos arriba: OK; además las URLs repetidas (con o sin barra final) se deduplican.
	probe := NewVersionProbe([]string{srv1.URL, srv1.URL + "/", srv2.URL}, time.Second)
	if err := probe(context.Background()); err != nil {
		t.Fatalf("con ambos hosts arriba debía pasar: %v", err)
	}
	if hits1.Load() != 1 || hits2.Load() != 1 {
		t.Fatalf("se esperaba 1 petición por host distinto (deduplicado), hubo %d y %d", hits1.Load(), hits2.Load())
	}

	// Si el segundo responde no-200, la sonda falla aunque el primero responda 200.
	status2.Store(http.StatusServiceUnavailable)
	if err := probe(context.Background()); err == nil {
		t.Fatal("si un host responde 503, la sonda debe fallar")
	}
}

func TestProbe_NeverCallsGenerate(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"version":"0.34.4"}`))
	}))
	defer srv.Close()

	probe := NewVersionProbe([]string{srv.URL}, time.Second)
	for i := 0; i < 3; i++ {
		if err := probe(context.Background()); err != nil {
			t.Fatalf("sonda %d falló: %v", i, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 3 {
		t.Fatalf("se esperaban 3 llamadas a /api/version, hubo %d: %v", len(paths), paths)
	}
	for _, p := range paths {
		if p == "/api/generate" || p == "/api/embed" {
			t.Fatalf("la sonda nunca debe llamar inferencia ni embeddings: %s", p)
		}
		if p != "/api/version" {
			t.Fatalf("ruta inesperada en la sonda: %s", p)
		}
	}
}
