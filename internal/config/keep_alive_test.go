package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

// TestLocalKeepAlive_DefaultsAndEnv: zero or absent is the default (30 minutes), the
// two variables reach the config through the real loader and the versioned YAML, a
// value without a unit does not start, and LLM_LOCAL_WARMUP=false turns the warmup off.
func TestLocalKeepAlive_DefaultsAndEnv(t *testing.T) {
	if DefaultLocalKeepAlive != 30*time.Minute {
		t.Fatalf("DefaultLocalKeepAlive = %s, want 30m", DefaultLocalKeepAlive)
	}
	if got := (LLMLocalConfig{}).EffectiveKeepAlive(); got != 30*time.Minute {
		t.Fatalf("absent: %s, want 30m", got)
	}
	if got := (LLMLocalConfig{KeepAlive: 0}).EffectiveKeepAlive(); got != 30*time.Minute {
		t.Fatalf("zero: %s, want 30m", got)
	}
	if got := (LLMLocalConfig{KeepAlive: -time.Minute}).EffectiveKeepAlive(); got != -time.Minute {
		t.Fatalf("negative must stay (forever): %s", got)
	}

	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")
	// The shell may export them (config/README.md suggests LLM_LOCAL_WARMUP=false on the
	// Mac): start from absent; t.Setenv restores them after the test.
	for _, name := range []string{"LLM_LOCAL_KEEP_ALIVE", "LLM_LOCAL_WARMUP"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load without variables: %v", err)
	}
	if got := cfg.LLM.Local.EffectiveKeepAlive(); got != 30*time.Minute {
		t.Fatalf("config.yaml keep_alive: %s, want 30m", got)
	}
	if !cfg.LLM.Local.Warmup {
		t.Fatalf("config.yaml (APP_ENV=local) must leave the warmup on")
	}

	// Zero through the loader is the default too: the worker never sends 0.
	t.Setenv("LLM_LOCAL_KEEP_ALIVE", "0")
	if cfg, err = Load(); err != nil {
		t.Fatalf("Load with 0: %v", err)
	}
	if got := cfg.LLM.Local.EffectiveKeepAlive(); got != 30*time.Minute {
		t.Fatalf("LLM_LOCAL_KEEP_ALIVE=0: %s, want 30m", got)
	}

	t.Setenv("LLM_LOCAL_KEEP_ALIVE", "2h")
	if cfg, err = Load(); err != nil {
		t.Fatalf("Load with 2h: %v", err)
	}
	if got := cfg.LLM.Local.EffectiveKeepAlive(); got != 2*time.Hour {
		t.Fatalf("LLM_LOCAL_KEEP_ALIVE=2h: %s", got)
	}

	t.Setenv("LLM_LOCAL_KEEP_ALIVE", "-1m")
	if cfg, err = Load(); err != nil {
		t.Fatalf("Load with -1m: %v", err)
	}
	if got := cfg.LLM.Local.EffectiveKeepAlive(); got != -time.Minute {
		t.Fatalf("LLM_LOCAL_KEEP_ALIVE=-1m: %s", got)
	}

	// Ollama reads "-1" without a unit as an error too: the worker must not start with it.
	t.Setenv("LLM_LOCAL_KEEP_ALIVE", "-1")
	if cfg, err = Load(); err == nil {
		t.Fatalf("LLM_LOCAL_KEEP_ALIVE=-1 (no unit) must not start, loaded %s", cfg.LLM.Local.KeepAlive)
	}
	if !strings.Contains(err.Error(), "llm.local.keep_alive") || !strings.Contains(err.Error(), "missing unit") {
		t.Fatalf("LLM_LOCAL_KEEP_ALIVE=-1 must fail for its missing unit, got: %v", err)
	}
	t.Logf("LLM_LOCAL_KEEP_ALIVE=-1: %v", err)

	// Back to absent (t.Setenv restores it after the test).
	if err := os.Unsetenv("LLM_LOCAL_KEEP_ALIVE"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLM_LOCAL_WARMUP", "false")
	if cfg, err = Load(); err != nil {
		t.Fatalf("Load with LLM_LOCAL_WARMUP=false: %v", err)
	}
	if cfg.LLM.Local.Warmup {
		t.Fatalf("LLM_LOCAL_WARMUP=false must turn the warmup off")
	}
}
