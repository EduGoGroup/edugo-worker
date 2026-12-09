package ollama

import (
	"maps"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// cloneOutputCaps copies the per-kind output token caps configured for the provider.
func cloneOutputCaps(in map[llm.CallKind]int) map[llm.CallKind]int {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}

// outputCapFor returns the output token cap (options.num_predict) for kind, or nil when
// no cap is configured for that call kind.
func outputCapFor(caps map[llm.CallKind]int, kind llm.CallKind) *int {
	if len(caps) == 0 {
		return nil
	}
	limit, ok := caps[kind]
	if !ok {
		return nil
	}
	return &limit
}
