package config

import (
	"os"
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
