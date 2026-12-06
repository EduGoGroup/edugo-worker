package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
)

// TestHarness_WarmupOnlyWithFlag: without -warmup the harness sends no load request;
// with it, the load goes to the run header (warmup), not to the first case; keep_alive
// is in the header either way.
func TestHarness_WarmupOnlyWithFlag(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"model":"m","response":"","done":true,"done_reason":"load","load_duration":3000000000,"total_duration":3100000000}`))
	}))
	defer srv.Close()
	sent := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}

	newProvider := func(calls *callRecorder) *ollama.Provider {
		return ollama.New(ollama.Config{BaseURL: srv.URL, Model: "m", KeepAlive: 30 * time.Minute, OnCall: calls.observer()})
	}

	t.Run("without -warmup", func(t *testing.T) {
		calls := newCallRecorder("")
		info := runInfo{}
		warmupHeader(&info, newProvider(calls), calls, 30*time.Minute, false, time.Minute)
		if n := len(sent()); n != 0 {
			t.Fatalf("without -warmup the harness must not load, got %d requests", n)
		}
		if info.Warmup != nil {
			t.Errorf("no warmup in the header without the flag: %+v", info.Warmup)
		}
		if info.KeepAlive != "30m0s" {
			t.Errorf("header keep_alive = %q, want 30m0s", info.KeepAlive)
		}
	})

	t.Run("with -warmup", func(t *testing.T) {
		calls := newCallRecorder("")
		info := runInfo{}
		warmupHeader(&info, newProvider(calls), calls, 30*time.Minute, true, time.Minute)
		got := sent()
		if len(got) != 1 || got[0] != `{"model":"m","prompt":"","stream":false,"keep_alive":"30m0s"}` {
			t.Fatalf("expected one load request, got %v", got)
		}
		if info.Warmup == nil || info.Warmup.DoneReason != "load" || info.Warmup.LoadDurationMS != 3000 ||
			info.Warmup.Status != http.StatusOK || info.Warmup.Error != "" {
			t.Fatalf("the load must be in the header: %+v", info.Warmup)
		}
		if first := calls.take(); len(first) != 0 {
			t.Errorf("the load must not go to the first case, got %d calls", len(first))
		}
		raw, err := json.Marshal(info)
		if err != nil {
			t.Fatal(err)
		}
		var header map[string]any
		_ = json.Unmarshal(raw, &header)
		if header["keep_alive"] != "30m0s" || header["warmup"] == nil {
			t.Errorf("header JSON lacks keep_alive or warmup: %s", raw)
		}
	})
}
