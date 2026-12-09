package config

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func clearHostEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "LLM_LOCAL_") || strings.HasPrefix(key, "EDUGO_WORKER_LLM_HOSTS_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestHosts_Defaults(t *testing.T) {
	llm := (&Config{}).GetLLMConfigWithDefaults()
	if llm.Temperature != 0 {
		t.Fatalf("Temperature = %v, want 0", llm.Temperature)
	}
	if llm.API.Provider != "anthropic" || llm.API.Timeout != 60*time.Second || llm.API.MaxTokens != 4096 {
		t.Fatalf("unexpected API defaults: %+v", llm.API)
	}
	if len(llm.Hosts) != 1 {
		t.Fatalf("expected 1 default host, got %d: %+v", len(llm.Hosts), llm.Hosts)
	}
	local, ok := llm.Hosts["local"]
	if !ok {
		t.Fatalf("expected host \"local\", got %+v", llm.Hosts)
	}
	if local.BaseURL != "http://localhost:11434" {
		t.Fatalf("BaseURL = %q, want http://localhost:11434", local.BaseURL)
	}
	if local.MaxInFlight != 1 {
		t.Fatalf("MaxInFlight = %d, want 1", local.MaxInFlight)
	}
	if local.KeepAlive != 30*time.Minute {
		t.Fatalf("KeepAlive = %s, want 30m", local.KeepAlive)
	}
	if local.Timeout != 120*time.Second {
		t.Fatalf("Timeout = %s, want 120s", local.Timeout)
	}
	if local.EmbedTimeout != 60*time.Second {
		t.Fatalf("EmbedTimeout = %s, want 60s", local.EmbedTimeout)
	}

	// Non-nil empty map must not invent "local".
	emptyCfg := &Config{LLM: LLMConfig{Hosts: map[string]LLMHostConfig{}}}
	if got := emptyCfg.GetLLMConfigWithDefaults(); len(got.Hosts) != 0 {
		t.Fatalf("empty non-nil Hosts must not invent local: %+v", got.Hosts)
	}

	// Non-local host must not invent "local", and placeholder BaseURL falls back to default.
	gpuCfg := &Config{LLM: LLMConfig{Hosts: map[string]LLMHostConfig{
		"gpu": {BaseURL: "${UNSET_URL}"},
	}}}
	gotGPU := gpuCfg.GetLLMConfigWithDefaults()
	if _, hasLocal := gotGPU.Hosts["local"]; hasLocal {
		t.Fatalf("explicit Hosts must not invent local: %+v", gotGPU.Hosts)
	}
	if gotGPU.Hosts["gpu"].BaseURL != DefaultHostBaseURL {
		t.Fatalf("placeholder BaseURL = %q, want %q", gotGPU.Hosts["gpu"].BaseURL, DefaultHostBaseURL)
	}

	// Load() with APP_ENV=local and default env (unset APP_ENV).
	t.Chdir("../..")
	t.Setenv("RABBITMQ_URL", "amqp://test")
	clearHostEnv(t)

	for _, envVal := range []string{"local", ""} {
		if envVal == "" {
			t.Setenv("APP_ENV", "")
			if err := os.Unsetenv("APP_ENV"); err != nil {
				t.Fatal(err)
			}
		} else {
			t.Setenv("APP_ENV", envVal)
		}

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load(APP_ENV=%q) failed: %v", envVal, err)
		}
		loaded := cfg.GetLLMConfigWithDefaults()
		h, ok := loaded.Hosts["local"]
		if !ok {
			t.Fatalf("Load(APP_ENV=%q): missing host \"local\"", envVal)
		}
		if h.BaseURL != "http://localhost:11434" || h.MaxInFlight != 1 ||
			h.KeepAlive != 30*time.Minute || h.Timeout != 120*time.Second || h.EmbedTimeout != 60*time.Second {
			t.Fatalf("Load(APP_ENV=%q): unexpected local host %+v", envVal, h)
		}
		if loaded.Temperature != 0 {
			t.Fatalf("Load(APP_ENV=%q): Temperature = %v, want 0", envVal, loaded.Temperature)
		}
	}
}

func TestHosts_LocalKeepsItsEnvVars(t *testing.T) {
	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")
	clearHostEnv(t)

	t.Setenv("LLM_LOCAL_BASE_URL", "http://ollama-local:11434")
	t.Setenv("LLM_LOCAL_MAX_IN_FLIGHT", "3")
	t.Setenv("LLM_LOCAL_KEEP_ALIVE", "45m")

	t.Setenv("EDUGO_WORKER_LLM_HOSTS_GPU_BASE_URL", "http://ollama-gpu:11434")
	t.Setenv("EDUGO_WORKER_LLM_HOSTS_GPU_TIMEOUT", "180s")
	t.Setenv("EDUGO_WORKER_LLM_HOSTS_GPU_EMBED_TIMEOUT", "90s")
	t.Setenv("EDUGO_WORKER_LLM_HOSTS_GPU_MAX_IN_FLIGHT", "2")
	t.Setenv("EDUGO_WORKER_LLM_HOSTS_GPU_KEEP_ALIVE", "1h")
	t.Setenv("EDUGO_WORKER_LLM_HOSTS_IGNORED_BASE_URL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	local, ok := cfg.LLM.Hosts["local"]
	if !ok {
		t.Fatalf("missing host \"local\"")
	}
	if local.BaseURL != "http://ollama-local:11434" || local.MaxInFlight != 3 || local.KeepAlive != 45*time.Minute {
		t.Fatalf("unexpected local host: %+v", local)
	}

	gpu, ok := cfg.LLM.Hosts["gpu"]
	if !ok {
		t.Fatalf("missing dynamically added host \"gpu\"")
	}
	if gpu.BaseURL != "http://ollama-gpu:11434" ||
		gpu.Timeout != 180*time.Second ||
		gpu.EmbedTimeout != 90*time.Second ||
		gpu.MaxInFlight != 2 ||
		gpu.KeepAlive != time.Hour {
		t.Fatalf("unexpected gpu host: %+v", gpu)
	}
	if _, exists := cfg.LLM.Hosts["ignored"]; exists {
		t.Fatalf("empty env var value must not create host")
	}

	t.Setenv("EDUGO_WORKER_LLM_HOSTS_GPU_TIMEOUT", "not-a-duration")
	if _, err := Load(); err == nil {
		t.Fatalf("malformed host duration must fail Load()")
	}
}

func TestHosts_RejectsBadNameOrDuplicateURL(t *testing.T) {
	base := func(hosts map[string]LLMHostConfig) *Config {
		return &Config{
			Messaging: MessagingConfig{RabbitMQ: RabbitMQConfig{URL: "amqp://test"}},
			LLM:       LLMConfig{Hosts: hosts},
		}
	}

	for _, badName := range []string{"api", "API", "Upper", "bad-dash", "abcdefghijklmnopqrstu", "1host"} {
		cfg := base(map[string]LLMHostConfig{
			badName: {BaseURL: "http://h:11434"},
		})
		if err := cfg.Validate(); !errors.Is(err, ErrInvalidLLMHost) {
			t.Fatalf("name %q: expected ErrInvalidLLMHost, got %v", badName, err)
		}
	}

	// Duplicate URLs after trailing slash normalization must fail.
	dupCfg := base(map[string]LLMHostConfig{
		"alpha": {BaseURL: "http://h:11434/"},
		"beta":  {BaseURL: "http://h:11434"},
	})
	if err := dupCfg.Validate(); !errors.Is(err, ErrInvalidLLMHost) {
		t.Fatalf("duplicate URL: expected ErrInvalidLLMHost, got %v", err)
	}

	// localhost vs 127.0.0.1 are distinct and pass.
	distinctCfg := base(map[string]LLMHostConfig{
		"local":                {BaseURL: "http://localhost:11434"},
		"abcdefghijklmnopqrst": {BaseURL: "http://127.0.0.1:11434"},
	})
	if err := distinctCfg.Validate(); err != nil {
		t.Fatalf("distinct URLs must pass: %v", err)
	}

	// Negative Timeout, EmbedTimeout, and MaxInFlight.
	if err := base(map[string]LLMHostConfig{
		"local": {BaseURL: "http://localhost:11434", Timeout: -time.Second},
	}).Validate(); !errors.Is(err, ErrInvalidLLMHost) {
		t.Fatalf("negative Timeout: expected ErrInvalidLLMHost, got %v", err)
	}

	if err := base(map[string]LLMHostConfig{
		"local": {BaseURL: "http://localhost:11434", EmbedTimeout: -time.Second},
	}).Validate(); !errors.Is(err, ErrInvalidLLMHost) {
		t.Fatalf("negative EmbedTimeout: expected ErrInvalidLLMHost, got %v", err)
	}

	if err := base(map[string]LLMHostConfig{
		"local": {BaseURL: "http://localhost:11434", MaxInFlight: -1},
	}).Validate(); !errors.Is(err, ErrInvalidInferenceCap) {
		t.Fatalf("negative MaxInFlight: expected ErrInvalidInferenceCap, got %v", err)
	}

	// Invalid host name injected via env must be rejected by Validate() during Load().
	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")
	clearHostEnv(t)
	t.Setenv("EDUGO_WORKER_LLM_HOSTS_BAD-DASH_BASE_URL", "http://bad-host:11434")
	if _, err := Load(); !errors.Is(err, ErrInvalidLLMHost) {
		t.Fatalf("invalid env host name: expected ErrInvalidLLMHost, got %v", err)
	}
}
