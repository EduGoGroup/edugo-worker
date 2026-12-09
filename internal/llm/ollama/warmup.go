package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// ErrWarmup marks a load request that did not leave the model loaded: a non-2xx status
// (the model is not installed, the runner died), a network failure, or a 2xx that is
// not a load. The worker logs it and goes on; the first real call loads the model.
var ErrWarmup = errors.New("ollama warmup failed")

// loadDoneReason is the done_reason Ollama gives to a request with an empty prompt: it
// schedules the model with the request's keep_alive and answers without generating
// (server/routes.go, v0.34.4 and v0.40.21).
const loadDoneReason = "load"

// warmupRequest is the body of a load request. It has no format, think nor options:
// temperature and seed do not change the load. If a ficha ever sends a load option
// (num_ctx and the like) in the real calls, the warmup has to send it too, or the
// first call reloads the model.
type warmupRequest struct {
	Model     string `json:"model"`
	Prompt    string `json:"prompt"`
	Stream    bool   `json:"stream"`
	KeepAlive string `json:"keep_alive,omitempty"`
}

// keepAliveValue is keep_alive as it goes in a body: a Go duration, always with a unit
// ("30m0s", "-1m0s"), which Ollama reads with time.ParseDuration. Zero is not sent, so
// the worker never sends 0 and a warmup never unloads the model.
func keepAliveValue(d time.Duration) string {
	if d == 0 {
		return ""
	}
	return d.String()
}

// Warmup asks Ollama to load the generation model without generating: POST
// /api/generate with an empty prompt and the provider's keep_alive (AR-MINT.3). It is a
// fourth exit point to the model, so it takes its turn like generateWith (HU-IA.10),
// uses the same client and leaves a "warmup" record. It returns that record (its
// load_duration is what the caller logs) and an error that wraps ErrWarmup when the
// model was not loaded; cancelled while waiting for the turn, no request is opened and
// the error also wraps the context's.
func (p *Provider) Warmup(ctx context.Context) (call llm.ModelCall, err error) {
	// The turn is acquired before building and opening the load request in loadHeld (HU-IA.10).
	release, err := p.limiter.Acquire(ctx)
	if err != nil {
		return llm.ModelCall{}, fmt.Errorf("%w: load request not sent: %w", ErrWarmup, err)
	}
	defer release()

	call, err = p.loadHeld(ctx)
	if err == nil && p.loaded != nil {
		p.loaded.Mark(p.model)
	}
	return call, err
}

// loadHeld performs the load HTTP request assuming the caller already holds the
// limiter turn. It emits the "warmup" telemetry record and kicks readiness on
// transport errors without context cancellation.
func (p *Provider) loadHeld(ctx context.Context) (call llm.ModelCall, err error) {
	bodyBytes, err := json.Marshal(warmupRequest{Model: p.model, KeepAlive: keepAliveValue(p.keepAlive)})
	if err != nil {
		return llm.ModelCall{}, fmt.Errorf("%w: marshaling the load request: %w", ErrWarmup, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/generate", bytes.NewReader(bodyBytes))
	if err != nil {
		return llm.ModelCall{}, fmt.Errorf("%w: creating the load request: %w", ErrWarmup, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	// One record per opened request, inside the turn and before any return; the
	// deferred emit also sets the returned record.
	trace := newCallTrace(llm.CallWarmup, p.model, 0)
	defer func() { call = trace.emit(p.onCall) }()

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		trace.failed(0, llm.CallErrorTransport)
		kickReadiness(p.readiness, ctx)
		return llm.ModelCall{}, fmt.Errorf("%w: load request failed: %w", ErrWarmup, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		trace.failed(resp.StatusCode, llm.CallErrorTransport)
		kickReadiness(p.readiness, ctx)
		return llm.ModelCall{}, fmt.Errorf("%w: reading the load answer: %w", ErrWarmup, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		text := strings.TrimSpace(string(body))
		trace.failed(resp.StatusCode, statusErrorKind(resp.StatusCode, text))
		return llm.ModelCall{}, fmt.Errorf("%w: ollama returned status %d: %s", ErrWarmup, resp.StatusCode, text)
	}

	var gr generateResponse
	if err := json.Unmarshal(body, &gr); err != nil {
		trace.failed(resp.StatusCode, llm.CallErrorDecode)
		return llm.ModelCall{}, fmt.Errorf("%w: parsing the load answer: %w", ErrWarmup, err)
	}
	trace.answered(resp.StatusCode, gr)
	if gr.DoneReason != loadDoneReason {
		return llm.ModelCall{}, fmt.Errorf("%w: expected done_reason %q, got done_reason %q",
			ErrWarmup, loadDoneReason, gr.DoneReason)
	}
	return llm.ModelCall{}, nil
}
