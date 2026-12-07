package config

import (
	"errors"
	"fmt"
	"time"
)

// Defaults of the lane resubscribe backoff when RabbitMQ closes a channel or connection (AR-MINT.4).
const (
	DefaultResubscribeInitialDelay = time.Second
	DefaultResubscribeMaxDelay     = 30 * time.Second
)

// ErrInvalidResubscribe marks a messaging.rabbitmq.resubscribe block the worker cannot run with.
var ErrInvalidResubscribe = errors.New("invalid resubscribe config")

// ResubscribeConfig configures the exponential backoff of each lane supervisor (AR-MINT.4).
type ResubscribeConfig struct {
	InitialDelay time.Duration `mapstructure:"initial_delay"`
	MaxDelay     time.Duration `mapstructure:"max_delay"`
}

// ResubscribeSettings is the resolved and validated messaging.rabbitmq.resubscribe block.
type ResubscribeSettings struct {
	InitialDelay time.Duration
	MaxDelay     time.Duration
}

// Settings resolves defaults and validates the resubscribe configuration with a typed error.
func (c ResubscribeConfig) Settings() (ResubscribeSettings, error) {
	s := ResubscribeSettings{
		InitialDelay: orDuration(c.InitialDelay, DefaultResubscribeInitialDelay),
		MaxDelay:     orDuration(c.MaxDelay, DefaultResubscribeMaxDelay),
	}
	if err := s.validate(); err != nil {
		return ResubscribeSettings{}, err
	}
	return s, nil
}

func (s ResubscribeSettings) validate() error {
	switch {
	case s.InitialDelay <= 0:
		return fmt.Errorf("%w: messaging.rabbitmq.resubscribe.initial_delay=%s (RABBITMQ_RESUBSCRIBE_INITIAL_DELAY) debe ser positivo",
			ErrInvalidResubscribe, s.InitialDelay)
	case s.MaxDelay <= 0:
		return fmt.Errorf("%w: messaging.rabbitmq.resubscribe.max_delay=%s (RABBITMQ_RESUBSCRIBE_MAX_DELAY) debe ser positivo",
			ErrInvalidResubscribe, s.MaxDelay)
	case s.MaxDelay < s.InitialDelay:
		return fmt.Errorf("%w: messaging.rabbitmq.resubscribe.max_delay=%s debe ser >= initial_delay=%s",
			ErrInvalidResubscribe, s.MaxDelay, s.InitialDelay)
	}
	return nil
}
