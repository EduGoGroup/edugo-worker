package config

import (
	"errors"
	"fmt"
	"time"
)

// Defaults of the local Ollama readiness probe (AR-MINT.4).
const (
	DefaultLocalHealthInterval        = 5 * time.Second
	DefaultLocalHealthTimeout         = 3 * time.Second
	DefaultLocalHealthFailuresToPause = 2
)

// ErrInvalidLocalHealth marks a llm.local.health block the worker cannot run with.
var ErrInvalidLocalHealth = errors.New("invalid local health config")

// LocalHealthConfig configures the cheap readiness probe against Ollama (GET /api/version)
// used to pause local inference turns while Ollama is unreachable (AR-MINT.4).
type LocalHealthConfig struct {
	Enabled         *bool         `mapstructure:"enabled"`
	Interval        time.Duration `mapstructure:"interval"`
	Timeout         time.Duration `mapstructure:"timeout"`
	FailuresToPause int           `mapstructure:"failures_to_pause"`
}

// LocalHealthSettings is the resolved and validated llm.local.health block.
type LocalHealthSettings struct {
	Enabled         bool
	Interval        time.Duration
	Timeout         time.Duration
	FailuresToPause int
}

// Settings resolves defaults and validates the local health configuration with a typed error.
func (c LocalHealthConfig) Settings() (LocalHealthSettings, error) {
	s := LocalHealthSettings{
		Enabled:         c.Enabled == nil || *c.Enabled,
		Interval:        orDuration(c.Interval, DefaultLocalHealthInterval),
		Timeout:         orDuration(c.Timeout, DefaultLocalHealthTimeout),
		FailuresToPause: c.FailuresToPause,
	}
	if s.FailuresToPause == 0 {
		s.FailuresToPause = DefaultLocalHealthFailuresToPause
	}
	if err := s.validate(); err != nil {
		return LocalHealthSettings{}, err
	}
	return s, nil
}

func (s LocalHealthSettings) validate() error {
	switch {
	case s.Interval < time.Second:
		return fmt.Errorf("%w: llm.local.health.interval=%s (LLM_LOCAL_HEALTH_INTERVAL) debe ser de al menos 1s",
			ErrInvalidLocalHealth, s.Interval)
	case s.Timeout <= 0:
		return fmt.Errorf("%w: llm.local.health.timeout=%s (LLM_LOCAL_HEALTH_TIMEOUT) debe ser positivo",
			ErrInvalidLocalHealth, s.Timeout)
	case s.Timeout >= s.Interval:
		return fmt.Errorf("%w: llm.local.health.timeout=%s (LLM_LOCAL_HEALTH_TIMEOUT) debe ser menor que interval=%s",
			ErrInvalidLocalHealth, s.Timeout, s.Interval)
	case s.FailuresToPause < 1:
		return fmt.Errorf("%w: llm.local.health.failures_to_pause=%d (LLM_LOCAL_HEALTH_FAILURES_TO_PAUSE) debe ser de al menos 1",
			ErrInvalidLocalHealth, s.FailuresToPause)
	}
	return nil
}
