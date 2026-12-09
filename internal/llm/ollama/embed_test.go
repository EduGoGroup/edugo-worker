package ollama

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

func TestEmbed_OK_Batch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			t.Errorf("path inesperado: %s", r.URL.Path)
		}
		var req embedRequest
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("body no parseable: %v", err)
		}
		if req.Model != "test-embed" {
			t.Errorf("modelo inesperado: %s", req.Model)
		}
		if len(req.Input) != 2 {
			t.Errorf("se esperaban 2 inputs, hubo %d", len(req.Input))
		}
		_ = json.NewEncoder(w).Encode(embedResponse{
			Embeddings: [][]float32{{0.1, 0.2, 0.3}, {0.4, 0.5, 0.6}},
		})
	}))
	defer srv.Close()

	p := NewEmbedder(EmbedConfig{BaseURL: srv.URL, Model: "test-embed"})
	vecs, err := p.Embed(context.Background(), []string{"hola", "mundo"})
	if err != nil {
		t.Fatalf("error inesperado: %v", err)
	}
	if len(vecs) != 2 {
		t.Fatalf("se esperaban 2 vectores, hubo %d", len(vecs))
	}
	if len(vecs[0]) != 3 || vecs[1][2] != 0.6 {
		t.Fatalf("vectores inesperados: %+v", vecs)
	}
}

func TestEmbed_EmptyInput_NoCall(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		called = true
	}))
	defer srv.Close()

	p := NewEmbedder(EmbedConfig{BaseURL: srv.URL, Model: "m"})
	vecs, err := p.Embed(context.Background(), nil)
	if err != nil {
		t.Fatalf("error inesperado: %v", err)
	}
	if len(vecs) != 0 {
		t.Fatalf("se esperaba slice vacío, hubo %d", len(vecs))
	}
	if called {
		t.Fatalf("un lote vacío no debe llamar al backend")
	}
}

func TestEmbed_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	p := NewEmbedder(EmbedConfig{BaseURL: srv.URL, Model: "m"})
	if _, err := p.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("se esperaba error por status 500")
	}
}

func TestEmbed_LengthMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Se piden 2 textos pero el backend devuelve un solo vector.
		_ = json.NewEncoder(w).Encode(embedResponse{Embeddings: [][]float32{{0.1, 0.2}}})
	}))
	defer srv.Close()

	p := NewEmbedder(EmbedConfig{BaseURL: srv.URL, Model: "m"})
	if _, err := p.Embed(context.Background(), []string{"a", "b"}); err == nil {
		t.Fatal("se esperaba error por mismatch de longitudes")
	}
}

func TestEmbed_ContextCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(embedResponse{Embeddings: [][]float32{{0.1}}})
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	p := NewEmbedder(EmbedConfig{BaseURL: srv.URL, Model: "m"})
	if _, err := p.Embed(ctx, []string{"x"}); err == nil {
		t.Fatal("se esperaba error por contexto cancelado")
	}
}

// An embedding batch and a generation share the local turn: they never meet in Ollama.
func TestEmbed_SharesLocalTurn(t *testing.T) {
	g := newGatedOllama(t)
	limiter, changes := watchedLimiter(1)
	embedder := NewEmbedder(EmbedConfig{BaseURL: g.srv.URL, Model: "e", Limiter: limiter})
	provider := New(Config{BaseURL: g.srv.URL, Model: "m", Limiter: limiter})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := embedder.Embed(context.Background(), []string{"x"}); err != nil {
			t.Errorf("Embed: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := provider.ReviewAnswer(context.Background(), llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"}); err != nil {
			t.Errorf("ReviewAnswer: %v", err)
		}
	}()

	// One of the two is being served and held there; the other one waits for the turn.
	select {
	case <-g.entered:
	case <-time.After(testGuard):
		t.Fatal("ninguna de las dos llegó al servidor")
	}
	waitQueued(t, changes, 1)
	if g.hits.Load() != 1 {
		t.Fatalf("llegaron %d peticiones con una sola en turno", g.hits.Load())
	}
	g.release <- struct{}{}
	g.serve(t, 1)
	wg.Wait()
	if g.peak.Load() != 1 || g.hits.Load() != 2 {
		t.Fatalf("el servidor vio %d a la vez en %d peticiones", g.peak.Load(), g.hits.Load())
	}
}

// TestEmbed_ReportsTimings: one /api/embed request leaves one "embed" record with its
// tokens, load and total (AR-MINT.2).
func TestEmbed_ReportsTimings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"model":"e","embeddings":[[0.1],[0.2]],"total_duration":80000000,` +
			`"load_duration":50000000,"prompt_eval_count":9}`))
	}))
	defer srv.Close()

	var (
		mu    sync.Mutex
		calls []llm.ModelCall
	)
	p := NewEmbedder(EmbedConfig{BaseURL: srv.URL, Model: "test-embed", OnCall: func(mc llm.ModelCall) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, mc)
	}})
	if _, err := p.Embed(context.Background(), []string{"uno", "dos"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("expected 1 record, got %d", len(calls))
	}
	c := calls[0]
	if c.Kind != llm.CallEmbed || c.Model != "test-embed" || c.Status != http.StatusOK || c.ErrorKind != "" {
		t.Errorf("record: %+v", c)
	}
	if c.PromptEvalCount != 9 || c.LoadDuration != 50*time.Millisecond || c.TotalDuration != 80*time.Millisecond || c.Wall <= 0 {
		t.Errorf("timings: %+v", c)
	}
	if c.Output != "" || c.DoneReason != "" {
		t.Errorf("an embedding carries no text nor done_reason: %+v", c)
	}
}

func TestEmbed_TransportErrorKicks(t *testing.T) {
	srv := httptest.NewServer(http.NewServeMux())
	url := srv.URL
	srv.Close()

	kicker := &spyKicker{}
	p := NewEmbedder(EmbedConfig{BaseURL: url, Model: "test-embed", Readiness: kicker})
	if _, err := p.Embed(context.Background(), []string{"hola"}); err == nil {
		t.Fatal("se esperaba error contra puerto cerrado")
	}
	if got := kicker.kicks.Load(); got != 1 {
		t.Fatalf("se esperaba 1 Kick por error de transporte en embed, hubo %d", got)
	}

	// Un estado HTTP 500 no dispara Kick.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()

	pErr := NewEmbedder(EmbedConfig{BaseURL: errSrv.URL, Model: "test-embed", Readiness: kicker})
	if _, err := pErr.Embed(context.Background(), []string{"hola"}); err == nil {
		t.Fatal("se esperaba error por status 500")
	}
	if got := kicker.kicks.Load(); got != 1 {
		t.Fatalf("un error HTTP 500 en embed no debe disparar Kick, hubo %d", got)
	}
}

func TestEmbed_MarksLoadedOnlyOnValidResponse(t *testing.T) {
	var mode int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
		case 2:
			_, _ = w.Write([]byte(`{invalid-json`))
		default:
			_ = json.NewEncoder(w).Encode(embedResponse{Embeddings: [][]float32{{0.1}}})
		}
	}))
	defer srv.Close()

	loaded := NewLoadedModel()
	e := NewEmbedder(EmbedConfig{BaseURL: srv.URL, Model: "emb-m", Loaded: loaded})

	// Empty batch and errors do not mark.
	if _, err := e.Embed(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	mode = 1
	if _, err := e.Embed(context.Background(), []string{"a"}); err == nil {
		t.Fatal("expected 500 error")
	}
	mode = 2
	if _, err := e.Embed(context.Background(), []string{"a"}); err == nil {
		t.Fatal("expected decode error")
	}
	loaded.mu.Lock()
	gotBefore := loaded.model
	loaded.mu.Unlock()
	if gotBefore != "" {
		t.Fatalf("expected empty loaded model after errors, got %q", gotBefore)
	}

	mode = 0
	if _, err := e.Embed(context.Background(), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	loaded.mu.Lock()
	gotAfter := loaded.model
	loaded.mu.Unlock()
	if gotAfter != "emb-m" {
		t.Fatalf("expected loaded model emb-m, got %q", gotAfter)
	}
}
