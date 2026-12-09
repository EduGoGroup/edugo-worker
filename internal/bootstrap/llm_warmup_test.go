package bootstrap

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// fakeOllama answers a load request (empty prompt) with done_reason "load" and any other
// generation with a valid verdict; it keeps every body as it arrived.
type fakeOllama struct {
	mu     sync.Mutex
	bodies []string
	status int // 0 is 200
	hold   bool
}

func (f *fakeOllama) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.bodies = append(f.bodies, string(raw))
	status, hold := f.status, f.hold
	f.mu.Unlock()
	if hold {
		<-r.Context().Done()
		return
	}
	if status != 0 {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"llama runner process has terminated"}`))
		return
	}
	var req map[string]any
	_ = json.Unmarshal(raw, &req)
	if req["prompt"] == "" {
		_, _ = w.Write([]byte(`{"model":"m","response":"","done":true,"done_reason":"load","load_duration":1500000000,"total_duration":1600000000}`))
		return
	}
	_, _ = w.Write([]byte(`{"model":"m","response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true,"done_reason":"stop"}`))
}

func (f *fakeOllama) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

// newWarmupBuilder builds the LLM resources against the fake Ollama with a logger that
// keeps every line.
func newWarmupBuilder(t *testing.T, url string, warmup bool) (*ResourceBuilder, *lineLogger) {
	t.Helper()
	warmupJSON := "null"
	if warmup {
		warmupJSON = `"gen_main"`
	}
	pol, src := loadOverlayPolicy(t, `{
  "version": 1,
  "environment": "local",
  "hosts": {
    "local": {
      "warmup": `+warmupJSON+`,
      "probe": { "enabled": false }
    }
  },
  "executors": {
    "gen_main": { "model": "m" }
  }
}`)
	cfg := &config.Config{}
	cfg.LLM.Hosts = map[string]config.LLMHostConfig{
		"local": {BaseURL: url, KeepAlive: 30 * time.Minute},
	}
	log := &lineLogger{}
	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = log
	return b.WithPolicy(pol, src).WithExecutors(), log
}

// waitLine waits for a line with that message and returns it.
func waitLine(t *testing.T, log *lineLogger, msg string) loggedLine {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if l, ok := findLine(log, msg); ok {
			return l
		}
		time.Sleep(10 * time.Millisecond)
	}
	log.mu.Lock()
	n := len(log.lines)
	log.mu.Unlock()
	t.Fatalf("no line %q in %d lines", msg, n)
	return loggedLine{}
}

func findLine(log *lineLogger, msg string) (loggedLine, bool) {
	log.mu.Lock()
	defer log.mu.Unlock()
	for _, l := range log.lines {
		if l.msg == msg {
			return l, true
		}
	}
	return loggedLine{}, false
}

// TestBuild_WarmsUpAndEveryCallCarriesKeepAlive is the flow test of CA-MINT.3: with the
// warmup on, building the LLM resources sends one load request with keep_alive, and a
// review afterwards carries it too.
func TestBuild_WarmsUpAndEveryCallCarriesKeepAlive(t *testing.T) {
	fake := &fakeOllama{}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()

	b, log := newWarmupBuilder(t, srv.URL, true)
	_, cleanup, err := b.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer func() { _ = cleanup() }()

	startup := waitLine(t, log, "✅ Host de inferencia configurado")
	fields := fieldMap(t, startup.fields)
	t.Logf("%s %q %v", startup.level, startup.msg, startup.fields)
	if fields["keep_alive"] != "30m0s" || fields["warmup"] != "gen_main" {
		t.Errorf("the startup line must say keep_alive and warmup: %v", fields)
	}

	loaded := waitLine(t, log, "modelo cargado")
	if loaded.level != "info" {
		t.Errorf("modelo cargado at %s, want info", loaded.level)
	}
	t.Logf("%s %q %v", loaded.level, loaded.msg, loaded.fields)
	lf := fieldMap(t, loaded.fields)
	if lf["load_duration_ms"] != int64(1500) || lf["model"] != "m" ||
		lf["host"] != "local" || lf["executor"] != "gen_main" || lf["previous"] != "" {
		t.Errorf("modelo cargado fields: %v", lf)
	}

	lane, err := b.Lane("review")
	if err != nil {
		t.Fatalf("lane review: %v", err)
	}
	if _, err := lane.Generate.ReviewAnswer(context.Background(), llm.ReviewRequest{
		QuestionType: llm.QuestionTypeShortAnswer, QuestionText: "q", ExpectedAnswer: "e", StudentAnswer: "s",
	}); err != nil {
		t.Fatalf("review: %v", err)
	}

	got := fake.requests()
	if len(got) != 2 {
		t.Fatalf("expected the load request and the review, got %d: %v", len(got), got)
	}
	if want := `{"model":"m","prompt":"","stream":false,"keep_alive":"30m0s"}`; got[0] != want {
		t.Errorf("load request:\n got: %s\nwant: %s", got[0], want)
	}
	if !strings.HasSuffix(got[1], `,"keep_alive":"30m0s"}`) {
		t.Errorf("the review does not carry keep_alive: %s", got[1])
	}
}

// TestBuild_WarmupFailureDoesNotStop: a failed warmup is one Warn with its text; the
// build ends without error.
func TestBuild_WarmupFailureDoesNotStop(t *testing.T) {
	fake := &fakeOllama{status: http.StatusInternalServerError}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()

	b, log := newWarmupBuilder(t, srv.URL, true)
	_, cleanup, err := b.Build()
	if err != nil {
		t.Fatalf("a failed warmup must not stop the build: %v", err)
	}
	defer func() { _ = cleanup() }()

	warn := waitLine(t, log, "calentamiento fallido; el worker sigue")
	if warn.level != "warn" {
		t.Errorf("level %s, want warn", warn.level)
	}
	t.Logf("%s %q %v", warn.level, warn.msg, warn.fields)
	wf := fieldMap(t, warn.fields)
	if wf["host"] != "local" || wf["executor"] != "gen_main" {
		t.Errorf("warn host/executor fields: %v", wf)
	}
	if text, _ := wf["error"].(string); !strings.Contains(text, "llama runner process has terminated") {
		t.Errorf("the Warn lost the error text: %v", wf)
	}
	if _, ok := findLine(log, "modelo cargado"); ok {
		t.Errorf("a failed warmup must not say the model is loaded")
	}
}

// TestBuild_WarmupDisabledAndCancelled: off, no request at startup; on against a server
// that holds the load, the cleanup cancels it and the goroutine is gone when it returns.
func TestBuild_WarmupDisabledAndCancelled(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		fake := &fakeOllama{}
		srv := httptest.NewServer(http.HandlerFunc(fake.handler))
		defer srv.Close()

		b, log := newWarmupBuilder(t, srv.URL, false)
		_, cleanup, err := b.Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		if n := len(fake.requests()); n != 0 {
			t.Errorf("warmup off: expected no request at startup, got %d", n)
		}
		if err := cleanup(); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		startup := waitLine(t, log, "✅ Host de inferencia configurado")
		if fields := fieldMap(t, startup.fields); fields["warmup"] != "" {
			t.Errorf("startup line warmup = %v, want empty", fields["warmup"])
		}
	})

	t.Run("cancelled by the cleanup", func(t *testing.T) {
		fake := &fakeOllama{hold: true}
		srv := httptest.NewServer(http.HandlerFunc(fake.handler))
		defer srv.Close()

		b, log := newWarmupBuilder(t, srv.URL, true)
		_, cleanup, err := b.Build()
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for len(fake.requests()) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if len(fake.requests()) != 1 {
			t.Fatalf("the load request never arrived")
		}

		done := make(chan error, 1)
		go func() { done <- cleanup() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("cleanup: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the cleanup did not stop the warmup goroutine")
		}
		// The goroutine already returned: its last line is written before the cleanup ends.
		cancelled, ok := findLine(log, "calentamiento cancelado al apagar")
		if !ok {
			t.Errorf("expected the cancelled warmup line before the cleanup returns")
		} else {
			cf := fieldMap(t, cancelled.fields)
			if cf["host"] != "local" || cf["executor"] != "gen_main" {
				t.Errorf("cancelled warmup fields: %v", cf)
			}
		}
		if _, ok := findLine(log, "modelo cargado"); ok {
			t.Errorf("a cancelled warmup must not say the model is loaded")
		}
	})
}

// TestKeepAliveLabel: a negative keep_alive is "forever" and the startup line says it.
func TestKeepAliveLabel(t *testing.T) {
	if got := keepAliveLabel(30 * time.Minute); got != "30m0s" {
		t.Errorf("30m: %q", got)
	}
	if got := keepAliveLabel(-time.Minute); got != "para siempre (-1m0s)" {
		t.Errorf("-1m: %q", got)
	}
}
