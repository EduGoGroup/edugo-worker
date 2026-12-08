package ollama

import (
	"encoding/json"
	"testing"
	"time"
)

// TestKeepAlive_EveryRequestCarriesIt is the first sentence of CA-MINT.3: every request
// the worker sends to Ollama (the ten generation kinds and embed) carries keep_alive,
// always with a unit; a negative one is "forever" for Ollama and goes out as such.
func TestKeepAlive_EveryRequestCarriesIt(t *testing.T) {
	cases := []struct {
		keepAlive time.Duration
		want      string
	}{
		{30 * time.Minute, "30m0s"},
		{2 * time.Hour, "2h0m0s"},
		{-time.Minute, "-1m0s"},
	}
	for _, c := range cases {
		t.Run(c.want, func(t *testing.T) {
			got := captureRequests(t, nil, c.keepAlive)
			paths := map[string]int{}
			for _, r := range got {
				var body map[string]any
				if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
					t.Fatalf("%s: body not JSON: %v", r.Name, err)
				}
				if body["keep_alive"] != c.want {
					t.Errorf("%s (%s): keep_alive = %v, want %q", r.Name, r.Path, body["keep_alive"], c.want)
				}
				paths[r.Path]++
			}
			if paths["/api/generate"] != 23 || paths["/api/embed"] != 1 {
				t.Errorf("expected 23 generate and 1 embed requests, got %v", paths)
			}
		})
	}
}
