package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
)

// EmbedConfig configura el cliente de embeddings Ollama. Se inyecta desde
// bootstrap/config; el cliente NUNCA lee env directo (D-039.3). No hay temperatura:
// embeder es determinista por definición (no muestrea).
type EmbedConfig struct {
	// BaseURL del servidor Ollama (ej. http://localhost:11434).
	BaseURL string
	// Model de embeddings a usar (ej. "nomic-embed-text"). El harness (plan 044 F1b)
	// decide el modelo final midiendo pares duplicados/no-duplicados reales.
	Model string
	// Timeout de la request HTTP. Embeder un lote chico es rápido: default 60s.
	Timeout time.Duration
	// Limiter is the local inference cap, shared with the generation provider: an
	// embedding batch takes one turn (HU-IA.10). nil is "no cap".
	Limiter *inferencecap.Limiter
	// OnCall receives one "embed" record per request opened (AR-MINT.2): tokens, load
	// and total. It runs inside the turn and must not block; nil records nothing.
	OnCall llm.ModelCallObserver
	// KeepAlive travels in every request as keep_alive, like ollama.Config.KeepAlive
	// (AR-MINT.3): the worker gives both the same value. Zero sends nothing.
	KeepAlive time.Duration
	// Readiness recibe un Kick() ante fallos de transporte sin cancelación del contexto.
	Readiness ReadinessKicker
	// Loaded tracks the currently loaded model on a shared Ollama host.
	Loaded *LoadedModel
}

// EmbedProvider es la implementación Ollama de llm.Embedder. Pega a POST
// {baseURL}/api/embed con model + input batch (contrato Ollama 0.31.x).
type EmbedProvider struct {
	baseURL    string
	model      string
	httpClient *http.Client
	limiter    *inferencecap.Limiter
	onCall     llm.ModelCallObserver
	keepAlive  time.Duration
	readiness  ReadinessKicker
	loaded     *LoadedModel
}

// NewEmbedder construye el cliente de embeddings Ollama a partir de su config.
func NewEmbedder(cfg EmbedConfig) *EmbedProvider {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &EmbedProvider{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		model:      cfg.Model,
		httpClient: &http.Client{Timeout: timeout},
		limiter:    cfg.Limiter,
		onCall:     cfg.OnCall,
		keepAlive:  cfg.KeepAlive,
		readiness:  cfg.Readiness,
		loaded:     cfg.Loaded,
	}
}

// Name identifica al cliente (para logs).
func (p *EmbedProvider) Name() string { return "ollama-embed:" + p.model }

// embedRequest es el body de POST /api/embed. input es un lote de textos.
type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
	// KeepAlive goes last and only when set (AR-MINT.3).
	KeepAlive string `json:"keep_alive,omitempty"`
}

// embedResponse es la respuesta: un vector por texto de entrada, mismo orden.
type embedResponse struct {
	Embeddings [][]float32 `json:"embeddings"`
	embedMetrics
}

// Embed vectoriza un lote de textos contra POST /api/embed. Devuelve un vector por
// texto en el mismo orden; un lote vacío no llama al backend. Valida que la cantidad
// de vectores devueltos coincida con la de textos.
func (p *EmbedProvider) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return [][]float32{}, nil
	}

	reqBody := embedRequest{Model: p.model, Input: texts, KeepAlive: keepAliveValue(p.keepAlive)}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshaling ollama embed request: %w", err)
	}

	url := p.baseURL + "/api/embed"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("creating ollama embed request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	// Turn asked right before the request opens: the wait is off the client clock.
	release, err := p.limiter.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("ollama embed request not sent: %w", err)
	}
	defer release()

	// One record per opened request, inside the turn and before any return.
	trace := newCallTrace(llm.CallEmbed, p.model, 0)
	defer trace.emit(p.onCall)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		trace.failed(0, llm.CallErrorTransport)
		kickReadiness(p.readiness, ctx)
		return nil, fmt.Errorf("ollama embed request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		trace.failed(resp.StatusCode, llm.CallErrorTransport)
		kickReadiness(p.readiness, ctx)
		return nil, fmt.Errorf("reading ollama embed response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		trace.failed(resp.StatusCode, llm.CallErrorHTTPStatus)
		return nil, fmt.Errorf("ollama embed returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var er embedResponse
	if err := json.Unmarshal(body, &er); err != nil {
		trace.failed(resp.StatusCode, llm.CallErrorDecode)
		return nil, fmt.Errorf("parsing ollama embed response: %w", err)
	}
	trace.embedded(resp.StatusCode, er.embedMetrics)
	p.loaded.Mark(p.model)
	if len(er.Embeddings) != len(texts) {
		return nil, fmt.Errorf("ollama embed returned %d vectors for %d texts", len(er.Embeddings), len(texts))
	}
	return er.Embeddings, nil
}
