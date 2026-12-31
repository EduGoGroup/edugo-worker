package ollama

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
)

type spyLogger struct {
	mu      sync.Mutex
	entries []string
}

func (l *spyLogger) add(entry string) {
	l.mu.Lock()
	l.entries = append(l.entries, entry)
	l.mu.Unlock()
}

func (l *spyLogger) has(entry string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.entries, entry)
}

func (l *spyLogger) Debug(m string, _ ...interface{})  { l.add("debug:" + m) }
func (l *spyLogger) Info(m string, _ ...interface{})   { l.add("info:" + m) }
func (l *spyLogger) Warn(m string, _ ...interface{})   { l.add("warn:" + m) }
func (l *spyLogger) Error(m string, _ ...interface{})  { l.add("error:" + m) }
func (l *spyLogger) Fatal(m string, _ ...interface{})  { l.add("fatal:" + m) }
func (l *spyLogger) Sync() error                       { return nil }
func (l *spyLogger) With(...interface{}) logger.Logger { return l }

type loadedMockSrv struct {
	srv         *httptest.Server
	mu          sync.Mutex
	events      []string
	active      atomic.Int32
	peak        atomic.Int32
	sleep       time.Duration
	loadStatus  int
	hijackLoad  bool
	failEmbed   atomic.Bool
	genMode     atomic.Int32 // 0=ok, 1=block, 2=badjson, 3=repeat_limit, 4=503
	firstLoadCh chan struct{}
}

func newLoadedMockSrv(t *testing.T, sleep time.Duration) *loadedMockSrv {
	t.Helper()
	m := &loadedMockSrv{sleep: sleep, firstLoadCh: make(chan struct{})}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := m.active.Add(1)
		for p := m.peak.Load(); cur > p && !m.peak.CompareAndSwap(p, cur); p = m.peak.Load() {
		}
		defer m.active.Add(-1)
		if r.URL.Path == "/api/embed" {
			m.record("embed")
			if m.failEmbed.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(embedResponse{Embeddings: [][]float32{{0.1}}})
			return
		}
		var req struct{ Model, Prompt string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Prompt == "" {
			m.record("load:" + req.Model)
			if m.hijackLoad {
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			time.Sleep(m.sleep)
			if m.loadStatus != 0 {
				w.WriteHeader(m.loadStatus)
				return
			}
			_, _ = w.Write([]byte(loadAnswer))
			return
		}
		m.record("generate:" + req.Model)
		time.Sleep(m.sleep)
		switch m.genMode.Load() {
		case 1:
			<-r.Context().Done()
		case 2:
			_, _ = w.Write([]byte(`{bad-json`))
		case 3:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(repeatLimitResponse))
		case 4:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			out, _ := json.Marshal(generateResponse{Response: `{"verdict":"correct","score":1,"feedback":"ok"}`, Done: true, generateMetrics: generateMetrics{DoneReason: "stop"}})
			_, _ = w.Write(out)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *loadedMockSrv) record(e string) {
	m.mu.Lock()
	if len(m.events) == 0 {
		close(m.firstLoadCh)
	}
	m.events = append(m.events, e)
	m.mu.Unlock()
}

func (m *loadedMockSrv) assertEvents(t *testing.T, want ...string) {
	t.Helper()
	m.mu.Lock()
	got := append([]string(nil), m.events...)
	m.mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("events=%v, want %v", got, want)
	}
}

func mustEmbed(t *testing.T, e *EmbedProvider, texts []string) {
	t.Helper()
	if _, err := e.Embed(context.Background(), texts); err != nil {
		t.Fatalf("Embed: %v", err)
	}
}

func mustReview(t *testing.T, p *Provider) {
	t.Helper()
	if err := reviewErr(context.Background(), p); err != nil {
		t.Fatalf("ReviewAnswer: %v", err)
	}
}

func reviewErr(ctx context.Context, p *Provider) error {
	_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionText: "q", StudentAnswer: "a"})
	return err
}

func TestLoaded_SwitchLoadsBeforeCall(t *testing.T) {
	m := newLoadedMockSrv(t, 80*time.Millisecond)
	log := &spyLogger{}
	loaded := NewLoadedModel().WithLogger(log, m.srv.URL)
	lim := inferencecap.New("local", 1, nil)
	// Both calls must succeed: the timeout only has to outlast the 80 ms the mock sleeps,
	// with room for a slow machine.
	pa := New(Config{BaseURL: m.srv.URL, Model: "model-a", Timeout: 10 * time.Second, Limiter: lim, Loaded: loaded})
	pb := New(Config{BaseURL: m.srv.URL, Model: "model-b", Timeout: 10 * time.Second, Limiter: lim, Loaded: loaded})
	loaded.RegisterProvider(pa, "exec-a")
	loaded.RegisterProvider(pb, "exec-b")

	errCh := make(chan error, 2)
	go func() { errCh <- reviewErr(context.Background(), pa) }()
	<-m.firstLoadCh
	go func() { errCh <- reviewErr(context.Background(), pb) }()
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
	}
	if m.peak.Load() != 1 {
		t.Fatalf("expected peak concurrency 1, got %d", m.peak.Load())
	}
	m.assertEvents(t, "load:model-a", "generate:model-a", "load:model-b", "generate:model-b")
	if !log.has("info:modelo cargado") {
		t.Fatal("expected info log 'modelo cargado'")
	}
}

func TestLoaded_SameModelNoLoad(t *testing.T) {
	m := newLoadedMockSrv(t, 0)
	p := New(Config{BaseURL: m.srv.URL, Model: "model-a", Loaded: NewLoadedModel()})
	mustReview(t, p)
	mustReview(t, p)
	m.assertEvents(t, "load:model-a", "generate:model-a", "generate:model-a")
}

func TestLoaded_LoadErrorDoesNotFailCall(t *testing.T) {
	t.Run("500 on preload", func(t *testing.T) {
		m := newLoadedMockSrv(t, 0)
		m.loadStatus = http.StatusInternalServerError
		log, kicker := &spyLogger{}, &spyKicker{}
		loaded := NewLoadedModel().WithLogger(log, m.srv.URL)
		p := New(Config{BaseURL: m.srv.URL, Model: "model-a", Loaded: loaded, Readiness: kicker})
		loaded.RegisterProvider(p, "review")
		mustReview(t, p)
		if !log.has("warn:carga previa fallida") || kicker.kicks.Load() != 0 {
			t.Fatalf("expected warn log and 0 kicks, got kicks=%d", kicker.kicks.Load())
		}
		mustReview(t, p)
		m.assertEvents(t, "load:model-a", "generate:model-a", "generate:model-a")
	})

	t.Run("transport error on preload kicks readiness", func(t *testing.T) {
		m := newLoadedMockSrv(t, 0)
		m.hijackLoad = true
		log, kicker := &spyLogger{}, &spyKicker{}
		p := New(Config{BaseURL: m.srv.URL, Model: "model-a", Loaded: NewLoadedModel().WithLogger(log, m.srv.URL), Readiness: kicker})
		mustReview(t, p)
		if !log.has("warn:carga previa fallida") || kicker.kicks.Load() != 1 {
			t.Fatalf("expected warn log and 1 kick, got kicks=%d", kicker.kicks.Load())
		}
	})
}

func TestLoaded_EmbedMarks(t *testing.T) {
	m, loaded := newLoadedMockSrv(t, 0), NewLoadedModel()
	p := New(Config{BaseURL: m.srv.URL, Model: "gen-m", Loaded: loaded})
	e := NewEmbedder(EmbedConfig{BaseURL: m.srv.URL, Model: "emb-m", Loaded: loaded})
	mustReview(t, p)
	mustEmbed(t, e, nil)
	m.failEmbed.Store(true)
	if _, err := e.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("expected embed 500 error")
	}
	mustReview(t, p)
	m.failEmbed.Store(false)
	mustEmbed(t, e, []string{"x"})
	mustReview(t, p)
	m.assertEvents(t, "load:gen-m", "generate:gen-m", "embed", "generate:gen-m", "embed", "load:gen-m", "generate:gen-m")
}

func TestLoaded_ForgetOnClose(t *testing.T) {
	m, loaded := newLoadedMockSrv(t, 0), NewLoadedModel()
	p := New(Config{BaseURL: m.srv.URL, Model: "model-a", Loaded: loaded})
	mustReview(t, p)
	loaded.Forget()
	mustReview(t, p)
	m.assertEvents(t, "load:model-a", "generate:model-a", "load:model-a", "generate:model-a")
}

func TestProvider_EnsureLoaded(t *testing.T) {
	m, loaded := newLoadedMockSrv(t, 0), NewLoadedModel()
	m.loadStatus = http.StatusInternalServerError
	pa := New(Config{BaseURL: m.srv.URL, Model: "a", Loaded: loaded})
	pb := New(Config{BaseURL: m.srv.URL, Model: "b", Loaded: loaded})
	if err := pa.EnsureLoaded(context.Background()); err == nil {
		t.Fatal("expected EnsureLoaded error when load fails")
	}
	m.loadStatus = 0
	for _, call := range []func(context.Context) error{pa.EnsureLoaded, pa.EnsureLoaded, pb.EnsureLoaded} {
		if err := call(context.Background()); err != nil {
			t.Fatalf("EnsureLoaded: %v", err)
		}
	}
	m.assertEvents(t, "load:a", "load:a", "load:b")
}

func TestProvider_TimedOutInARow(t *testing.T) {
	if def := New(Config{BaseURL: "http://127.0.0.1:1", Model: "m"}); def.TimeoutsToService() != 0 {
		t.Fatalf("default TimeoutsToService=%d, want 0", def.TimeoutsToService())
	}
	srv := newLoadedMockSrv(t, 0)
	srv.genMode.Store(1)
	p := New(Config{BaseURL: srv.srv.URL, Model: "m", Timeout: 40 * time.Millisecond, TimeoutsToService: 3})
	if p.TimeoutsToService() != 3 {
		t.Fatalf("TimeoutsToService=%d, want 3", p.TimeoutsToService())
	}
	_ = reviewErr(context.Background(), p)
	stepCtx, cancelStep := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelStep()
	_ = reviewErr(stepCtx, p)
	if p.TimedOutInARow() != 2 {
		t.Fatalf("expected 2 timeouts in a row, got %d", p.TimedOutInARow())
	}
	// From here on the short timeout is only for the call the server hangs on. A call the
	// server answers, and the cancelled one below, get a generous timeout, so a slow
	// machine cannot turn them into a timeout.
	const hangTimeout, answerTimeout = 40 * time.Millisecond, 10 * time.Second
	for _, m := range []int32{0, 2, 3, 4} {
		srv.genMode.Store(1)
		p.httpClient.Timeout = hangTimeout
		_ = reviewErr(context.Background(), p)
		srv.genMode.Store(m)
		p.httpClient.Timeout = answerTimeout
		_ = reviewErr(context.Background(), p)
		if p.TimedOutInARow() != 0 {
			t.Fatalf("mode %d: expected reset to 0, got %d", m, p.TimedOutInARow())
		}
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	srv.genMode.Store(1)
	go func() { time.Sleep(15 * time.Millisecond); cancel() }()
	_ = reviewErr(cancelCtx, p)
	expiredCtx, cancelExp := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExp()
	_ = reviewErr(expiredCtx, p)
	closed := httptest.NewServer(nil)
	closed.Close()
	pRefused := New(Config{BaseURL: closed.URL, Model: "m", Timeout: 100 * time.Millisecond})
	_ = reviewErr(context.Background(), pRefused)
	if p.TimedOutInARow() != 0 || pRefused.TimedOutInARow() != 0 {
		t.Fatalf("expected 0 timeouts, got p=%d refused=%d", p.TimedOutInARow(), pRefused.TimedOutInARow())
	}
}
