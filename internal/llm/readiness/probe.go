package readiness

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const defaultProbeTimeout = 3 * time.Second

// NewVersionProbe construye una sonda barata contra GET <host>/api/version sin tocar el
// modelo (/api/generate ni /api/embed). Deduplica URLs repetidas y exige HTTP 200 en
// cada host distinto configurado.
func NewVersionProbe(baseURLs []string, timeout time.Duration) ProbeFunc {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	hosts := deduplicateHosts(baseURLs)
	client := &http.Client{Timeout: timeout}

	return func(ctx context.Context) error {
		for _, host := range hosts {
			if err := checkVersion(ctx, client, host); err != nil {
				return err
			}
		}
		return nil
	}
}

func deduplicateHosts(baseURLs []string) []string {
	seen := make(map[string]struct{}, len(baseURLs))
	out := make([]string, 0, len(baseURLs))
	for _, raw := range baseURLs {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func checkVersion(ctx context.Context, client *http.Client, baseURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/version", nil)
	if err != nil {
		return fmt.Errorf("creando sonda para %s: %w", baseURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("sonda a %s falló: %w", baseURL, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sonda a %s devolvió estado %d", baseURL, resp.StatusCode)
	}
	return nil
}
