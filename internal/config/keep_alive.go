package config

import "time"

// DefaultLocalKeepAlive is how long Ollama keeps a model loaded after each request of
// the worker when nothing else is said (AR-MINT.3): the same 30 minutes mint runs with
// (OLLAMA_KEEP_ALIVE=30m) instead of Ollama's 5. The harness uses it too.
const DefaultLocalKeepAlive = 30 * time.Minute

// EffectiveKeepAlive is the keep_alive every request to Ollama carries: zero or absent
// is the default, so the worker never sends 0 (which would unload the model); a
// negative value is "forever" and stays as it is.
func (c LLMLocalConfig) EffectiveKeepAlive() time.Duration {
	if c.KeepAlive == 0 {
		return DefaultLocalKeepAlive
	}
	return c.KeepAlive
}
