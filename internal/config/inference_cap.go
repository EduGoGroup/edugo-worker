package config

import "errors"

// Default caps of inferences in flight (HU-IA.10). Local is what was measured as healthy
// against one Ollama (one generation at a time); API is a ceiling on spend and requests.
const (
	DefaultLocalMaxInFlight = 1
	DefaultAPIMaxInFlight   = 4
)

// ErrInvalidInferenceCap marks a negative max_in_flight: the worker does not start.
var ErrInvalidInferenceCap = errors.New("invalid inference cap")

// EffectiveMaxInFlight returns the host's concurrency cap, defaulting to DefaultLocalMaxInFlight when zero.
func (h LLMHostConfig) EffectiveMaxInFlight() int {
	if h.MaxInFlight == 0 {
		return DefaultLocalMaxInFlight
	}
	return h.MaxInFlight
}

// EffectiveMaxInFlight returns the API provider's concurrency cap, defaulting to DefaultAPIMaxInFlight when zero.
func (c LLMAPIConfig) EffectiveMaxInFlight() int {
	if c.MaxInFlight == 0 {
		return DefaultAPIMaxInFlight
	}
	return c.MaxInFlight
}
