package config

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultHostBaseURL is the default Ollama base URL when omitted or unexpanded.
	DefaultHostBaseURL = "http://localhost:11434"
	// DefaultHostTimeout is the default HTTP timeout for generation requests to an Ollama host.
	DefaultHostTimeout = 120 * time.Second
	// DefaultHostEmbedTimeout is the default HTTP timeout for embedding requests to an Ollama host.
	DefaultHostEmbedTimeout = 60 * time.Second

	envHostsPrefix = "EDUGO_WORKER_LLM_HOSTS_"
)

// ErrInvalidLLMHost marks an invalid host name, negative timeout, or duplicate host URL.
var ErrInvalidLLMHost = errors.New("invalid llm host config")

var hostNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,19}$`)

var envHostSuffixes = []string{
	"_EMBED_TIMEOUT",
	"_MAX_IN_FLIGHT",
	"_KEEP_ALIVE",
	"_BASE_URL",
	"_TIMEOUT",
}

// LLMHostConfig configures a named Ollama host (URL, concurrency cap, keep-alive, and timeouts).
type LLMHostConfig struct {
	BaseURL      string        `mapstructure:"base_url"`
	MaxInFlight  int           `mapstructure:"max_in_flight"`
	KeepAlive    time.Duration `mapstructure:"keep_alive"`
	Timeout      time.Duration `mapstructure:"timeout"`
	EmbedTimeout time.Duration `mapstructure:"embed_timeout"`
}

// WithDefaults returns a copy of h with zero or unexpanded fields populated with defaults.
func (h LLMHostConfig) WithDefaults() LLMHostConfig {
	trimmed := strings.TrimSpace(h.BaseURL)
	if trimmed == "" || (strings.HasPrefix(trimmed, "${") && strings.HasSuffix(trimmed, "}")) {
		h.BaseURL = DefaultHostBaseURL
	}
	h.MaxInFlight = h.EffectiveMaxInFlight()
	h.KeepAlive = h.EffectiveKeepAlive()
	if h.Timeout == 0 {
		h.Timeout = DefaultHostTimeout
	}
	if h.EmbedTimeout == 0 {
		h.EmbedTimeout = DefaultHostEmbedTimeout
	}
	return h
}

// NormalizeHostURL trims whitespace and trailing slashes so equivalent URLs compare equal.
func NormalizeHostURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func (c LLMConfig) resolvedHosts() map[string]LLMHostConfig {
	if c.Hosts == nil {
		return map[string]LLMHostConfig{"local": (LLMHostConfig{}).WithDefaults()}
	}
	out := make(map[string]LLMHostConfig, len(c.Hosts))
	for name, h := range c.Hosts {
		out[name] = h.WithDefaults()
	}
	return out
}

// Validate verifies API inference caps and every configured host (name, limits, and unique URL).
func (c LLMConfig) Validate() error {
	if c.API.MaxInFlight < 0 {
		return fmt.Errorf("%w: llm.api.max_in_flight=%d (LLM_API_MAX_IN_FLIGHT) cannot be negative",
			ErrInvalidInferenceCap, c.API.MaxInFlight)
	}

	names := make([]string, 0, len(c.Hosts))
	for name := range c.Hosts {
		names = append(names, name)
	}
	sort.Strings(names)

	seenURLs := make(map[string]string, len(names))
	for _, name := range names {
		if name == "api" || !hostNamePattern.MatchString(name) {
			return fmt.Errorf("%w: invalid host name %q (must match ^[a-z][a-z0-9_]{0,19}$ and cannot be \"api\")",
				ErrInvalidLLMHost, name)
		}
		h := c.Hosts[name]
		if h.MaxInFlight < 0 {
			return fmt.Errorf("%w: llm.hosts.%s.max_in_flight=%d cannot be negative",
				ErrInvalidInferenceCap, name, h.MaxInFlight)
		}
		if h.Timeout < 0 {
			return fmt.Errorf("%w: llm.hosts.%s.timeout=%s cannot be negative",
				ErrInvalidLLMHost, name, h.Timeout)
		}
		if h.EmbedTimeout < 0 {
			return fmt.Errorf("%w: llm.hosts.%s.embed_timeout=%s cannot be negative",
				ErrInvalidLLMHost, name, h.EmbedTimeout)
		}
		url := NormalizeHostURL(h.WithDefaults().BaseURL)
		if url == "" {
			return fmt.Errorf("%w: llm.hosts.%s.base_url cannot be empty", ErrInvalidLLMHost, name)
		}
		if prev, exists := seenURLs[url]; exists {
			return fmt.Errorf("%w: hosts %q and %q share the same base URL %q",
				ErrInvalidLLMHost, prev, name, url)
		}
		seenURLs[url] = name
	}
	return nil
}

func (c *LLMConfig) applyEnvHosts(environ []string) error {
	for _, entry := range environ {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || val == "" {
			continue
		}
		rest, hasPrefix := strings.CutPrefix(key, envHostsPrefix)
		if !hasPrefix {
			continue
		}
		matchedSuffix := ""
		for _, suffix := range envHostSuffixes {
			if strings.HasSuffix(rest, suffix) {
				matchedSuffix = suffix
				break
			}
		}
		if matchedSuffix == "" {
			continue
		}
		host := strings.ToLower(strings.TrimSuffix(rest, matchedSuffix))
		if host == "" {
			continue
		}
		if c.Hosts == nil {
			c.Hosts = make(map[string]LLMHostConfig)
		}
		h := c.Hosts[host]
		switch matchedSuffix {
		case "_BASE_URL":
			h.BaseURL = val
		case "_MAX_IN_FLIGHT":
			n, err := strconv.Atoi(val)
			if err != nil {
				return fmt.Errorf("%w: invalid %s=%q: %w", ErrInvalidLLMHost, key, val, err)
			}
			h.MaxInFlight = n
		case "_KEEP_ALIVE":
			d, err := time.ParseDuration(val)
			if err != nil {
				return fmt.Errorf("%w: invalid %s=%q: %w", ErrInvalidLLMHost, key, val, err)
			}
			h.KeepAlive = d
		case "_TIMEOUT":
			d, err := time.ParseDuration(val)
			if err != nil {
				return fmt.Errorf("%w: invalid %s=%q: %w", ErrInvalidLLMHost, key, val, err)
			}
			h.Timeout = d
		case "_EMBED_TIMEOUT":
			d, err := time.ParseDuration(val)
			if err != nil {
				return fmt.Errorf("%w: invalid %s=%q: %w", ErrInvalidLLMHost, key, val, err)
			}
			h.EmbedTimeout = d
		}
		c.Hosts[host] = h
	}
	return nil
}
