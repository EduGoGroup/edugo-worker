package config

import (
	"errors"
	"testing"
)

func TestInferenceCap_Defaults(t *testing.T) {
	if got := (LLMHostConfig{}).EffectiveMaxInFlight(); got != 1 {
		t.Fatalf("default host MaxInFlight = %d, want 1", got)
	}
	if got := (LLMAPIConfig{}).EffectiveMaxInFlight(); got != 4 {
		t.Fatalf("default API MaxInFlight = %d, want 4", got)
	}

	if got := (LLMHostConfig{MaxInFlight: 3}).EffectiveMaxInFlight(); got != 3 {
		t.Fatalf("configured host MaxInFlight = %d, want 3", got)
	}
	if got := (LLMAPIConfig{MaxInFlight: 9}).EffectiveMaxInFlight(); got != 9 {
		t.Fatalf("configured API MaxInFlight = %d, want 9", got)
	}
}

// The two variables reach the config through the real loader and the versioned YAML.
func TestInferenceCap_Env(t *testing.T) {
	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")
	clearHostEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load without variables: %v", err)
	}
	if local, api := cfg.LLM.Hosts["local"].EffectiveMaxInFlight(), cfg.LLM.API.EffectiveMaxInFlight(); local != 1 || api != 4 {
		t.Fatalf("config.yaml: local=%d api=%d", local, api)
	}

	t.Setenv("LLM_LOCAL_MAX_IN_FLIGHT", "2")
	t.Setenv("LLM_API_MAX_IN_FLIGHT", "7")
	if cfg, err = Load(); err != nil {
		t.Fatalf("Load with variables: %v", err)
	}
	if local, api := cfg.LLM.Hosts["local"].EffectiveMaxInFlight(), cfg.LLM.API.EffectiveMaxInFlight(); local != 2 || api != 7 {
		t.Fatalf("from env: local=%d api=%d", local, api)
	}

	t.Setenv("LLM_LOCAL_MAX_IN_FLIGHT", "-1")
	if _, err = Load(); !errors.Is(err, ErrInvalidInferenceCap) {
		t.Fatalf("negative cap must not start: %v", err)
	}
}

func TestInferenceCap_RejectsNegative(t *testing.T) {
	base := Config{}
	base.Messaging.RabbitMQ.URL = "amqp://test"

	for name, mutate := range map[string]func(*Config){
		"local": func(c *Config) {
			c.LLM.Hosts = map[string]LLMHostConfig{"local": {MaxInFlight: -1}}
		},
		"api": func(c *Config) { c.LLM.API.MaxInFlight = -3 },
	} {
		cfg := base
		mutate(&cfg)
		if err := cfg.Validate(); !errors.Is(err, ErrInvalidInferenceCap) {
			t.Fatalf("negative %s: expected ErrInvalidInferenceCap, got %v", name, err)
		}
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("zero is default, not an error: %v", err)
	}
}
