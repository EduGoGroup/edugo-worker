// Package ollama implementa llm.LLMProvider hablando con un servidor Ollama
// local (HTTP). Es la variante "local" de D-039.3: sin credenciales externas, el
// modelo corre en la máquina/host indicado por config.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// ErrRepeatLimit marks Ollama's 500 "token repeat limit reached": the model got stuck
// repeating one token and Ollama aborted the prediction. The server is fine; it is the
// model's output that failed, so it wraps llm.ErrLLMQuality (HU-IA.9).
var ErrRepeatLimit = fmt.Errorf("%w: ollama cortó un bucle de repetición del modelo", llm.ErrLLMQuality)

// ErrOutputCapped marca una respuesta de Ollama cortada por longitud (done_reason: "length"):
// el modelo agotó el presupuesto de tokens de salida antes de terminar. El servidor está sano;
// es la salida del modelo la que falló, así que envuelve llm.ErrLLMQuality (HU-MINT.1).
var ErrOutputCapped = fmt.Errorf("%w: salida de ollama cortada por longitud", llm.ErrLLMQuality)

// repeatLimitBody is the text Ollama 0.34.4 puts in the body of that 500.
const repeatLimitBody = "token repeat limit reached"

// materialRetrySeed is the fixed, non-zero seed of the material quality retries: at the
// retry temperature it makes the draw repeatable from one run to the next (HU-IA.9).
const materialRetrySeed = 7919

// ReadinessKicker adelanta la sonda de disponibilidad local cuando una petición falla por
// transporte sin cancelación del contexto (AR-MINT.4).
type ReadinessKicker interface {
	Kick()
}

// Config configura el provider Ollama. Se inyecta desde bootstrap/config; el
// provider NUNCA lee env directo (D-039.3).
type Config struct {
	// BaseURL del servidor Ollama (ej. http://localhost:11434).
	BaseURL string
	// Model a usar (ej. "llama3.1", "qwen2.5:7b").
	Model string
	// Timeout de la request HTTP. Generar puede ser lento en CPU: default 120s.
	Timeout time.Duration
	// Temperature del muestreo. TODAS las llamadas del worker piden JSON
	// estructurado (extracción/clasificación/juicio binario), no prosa creativa:
	// el default 0 = greedy determinista hace la corrección REPRODUCIBLE (mismo
	// intento ⇒ mismo veredicto). Sin fijarla, Ollama usa 0.8 y el veredicto
	// parpadea entre corridas (medido en 045: criterios open_ended que oscilaban
	// correct/incorrect sin cambiar el input).
	Temperature float64
	// Limiter caps the inferences in flight against this Ollama (HU-IA.10). Every
	// generation asks its turn right before the HTTP request opens; nil is "no cap".
	Limiter *inferencecap.Limiter
	// OnCall receives one record per request opened against Ollama: kind, tokens,
	// timings, done_reason and the raw output (AR-MINT.2). It runs inside the turn,
	// before the method returns (also before an error), so it must not block. nil is
	// today's behaviour: nothing is recorded and no request changes.
	OnCall llm.ModelCallObserver
	// KeepAlive is how long Ollama keeps the model loaded after each request
	// (AR-MINT.3). It travels in every request as keep_alive and rules over the
	// server's OLLAMA_KEEP_ALIVE; negative is "forever". Zero sends nothing: the
	// server decides, and the body is the one of before AR-MINT.3.
	KeepAlive time.Duration
	// Readiness recibe un Kick() ante fallos de transporte sin cancelación del contexto.
	Readiness ReadinessKicker
	// OutputCaps holds the per-CallKind output token caps (options.num_predict) from policy; nil means no caps.
	OutputCaps map[llm.CallKind]int
	// Loaded tracks the currently loaded model on a shared Ollama host so model switches pre-load inside the turn.
	Loaded *LoadedModel
	// TimeoutsToService sets the consecutive timeout threshold reported by TimeoutsToService.
	TimeoutsToService int
}

// Provider es la implementación Ollama de llm.LLMProvider.
type Provider struct {
	baseURL           string
	model             string
	temperature       float64
	httpClient        *http.Client
	limiter           *inferencecap.Limiter
	onCall            llm.ModelCallObserver
	keepAlive         time.Duration
	readiness         ReadinessKicker
	outputCaps        map[llm.CallKind]int
	loaded            *LoadedModel
	timeoutsToService int
	timedOutInARow    atomic.Int32
}

// New construye el provider Ollama a partir de su config.
func New(cfg Config) *Provider {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Provider{
		baseURL:           strings.TrimRight(cfg.BaseURL, "/"),
		model:             cfg.Model,
		temperature:       cfg.Temperature,
		httpClient:        &http.Client{Timeout: timeout},
		limiter:           cfg.Limiter,
		onCall:            cfg.OnCall,
		keepAlive:         cfg.KeepAlive,
		readiness:         cfg.Readiness,
		outputCaps:        cloneOutputCaps(cfg.OutputCaps),
		loaded:            cfg.Loaded,
		timeoutsToService: cfg.TimeoutsToService,
	}
}

// Name identifica al provider.
func (p *Provider) Name() string { return "ollama:" + p.model }

// TimedOutInARow returns the number of consecutive calls that timed out without an HTTP response.
func (p *Provider) TimedOutInARow() int { return int(p.timedOutInARow.Load()) }

// TimeoutsToService returns the configured consecutive timeout threshold.
func (p *Provider) TimeoutsToService() int { return p.timeoutsToService }

// generateRequest es el body de POST /api/generate. Format es "json" (fuerza a
// Ollama a emitir JSON válido) o, en las llamadas del carril de revisión, el JSON
// Schema de la salida de esa llamada (HU-INF.5): Ollama restringe la forma al
// generar. Medido con Ollama 0.34.4 (P9.1).
type generateRequest struct {
	Model  string          `json:"model"`
	Prompt string          `json:"prompt"`
	Stream bool            `json:"stream"`
	Format json.RawMessage `json:"format,omitempty"`
	// Think desactiva el "thinking" de los modelos que lo soportan (qwen3, etc.).
	// Con format:"json" el razonamiento se corta y deja el objeto vacío `{}`
	// (verdict/score/feedback en cero): una review IA engañosa. Forzar think:false
	// hace que el modelo emita directamente el JSON pedido. En modelos sin thinking
	// Ollama ignora el campo (inocuo). Se envía siempre (sin omitempty) para que el
	// false explícito llegue al servidor.
	Think bool `json:"think"`
	// Options son las opciones de muestreo de Ollama (temperature, etc.). Se omite
	// si es nil para no alterar el comportamiento cuando no se configura nada.
	Options *generateOptions `json:"options,omitempty"`
	// KeepAlive is the last field on purpose: with it, the body of before AR-MINT.3
	// only gains a suffix (request_bytes_test.go). Empty is not sent.
	KeepAlive string `json:"keep_alive,omitempty"`
}

// generateOptions son las opciones de muestreo de Ollama que el worker fija: la
// temperatura siempre, el tope de tokens de salida por tipo cuando aplica (HU-MINT.1)
// y, solo en los reintentos del material, la semilla (HU-IA.9).
type generateOptions struct {
	Temperature float64 `json:"temperature"`
	// Seed es nil salvo en un reintento de «leer» o «preguntar»: sin ella, el cuerpo
	// de la petición es el de siempre.
	Seed *int `json:"seed,omitempty"`
	// NumPredict fija el tope de tokens de salida (options.num_predict) según el tipo de
	// llamada; nil deja la petición sin tope explícito (GenerateAssessment y PrepareQuestion).
	NumPredict *int `json:"num_predict,omitempty"`
}

// generateResponse es la respuesta (con stream:false, un solo objeto), con los tiempos
// y los tokens que Ollama manda junto al texto (AR-MINT.2).
type generateResponse struct {
	Response string `json:"response"`
	Done     bool   `json:"done"`
	generateMetrics
}

// generation is what one /api/generate request leaves inside the package: the text and
// its record (done_reason and tokens, for the per-kind cap of HU-MINT.1).
type generation struct {
	text string
	call llm.ModelCall
}

// GenerateAssessment pide al modelo un JSON del contrato assessment_import v1.
func (p *Provider) GenerateAssessment(ctx context.Context, material llm.MaterialInput, params llm.GenerationParams) (json.RawMessage, error) {
	prompt := llm.BuildGenerationPrompt(material, params)
	out, err := p.generate(ctx, llm.CallGenerateAssessment, prompt)
	if err != nil {
		return nil, err
	}
	return llm.ExtractJSON(out)
}

// jsonFormat es el modo JSON sin esquema de Ollama, el de las llamadas que no son del
// carril de revisión (generación, preparación, material, relevancia).
var jsonFormat = json.RawMessage(`"json"`)

// ReviewAnswer pide al modelo la corrección de una respuesta, con el esquema de su
// tipo de pregunta en format. El resultado lleva el crudo: lo revalida quien llama.
func (p *Provider) ReviewAnswer(ctx context.Context, req llm.ReviewRequest) (llm.ReviewResult, error) {
	schema := llm.VerdictSchema(llm.ReviewVerdicts(req.QuestionType)).JSON()
	out, err := p.generateFormat(ctx, llm.CallReviewAnswer, llm.BuildReviewPrompt(req), p.temperatureFor(req.Temperature), schema)
	if err != nil {
		return llm.ReviewResult{}, err
	}
	return llm.DecodeVerdictOutput(out, "corrección")
}

// PrepareQuestion pide al modelo el artefacto de preparación (JSON crudo del
// contrato llm_prep v1). Hereda el mismo camino que review: format:"json" +
// think:false (fix e7c70fe) para que qwen3 emita el objeto directo, sin el `{}` del
// thinking. El caller valida el JSON contra el contrato antes de persistirlo.
func (p *Provider) PrepareQuestion(ctx context.Context, req llm.PrepRequest) (json.RawMessage, error) {
	prompt := llm.BuildPrepPrompt(req)
	out, err := p.generateFormat(ctx, llm.CallPrepareQuestion, prompt, p.temperatureFor(req.Temperature), jsonFormat)
	if err != nil {
		return nil, err
	}
	raw, err := llm.ExtractJSON(out)
	if err != nil {
		// An output without a JSON object is the model's fault: quality (debt 184).
		return nil, fmt.Errorf("%w: %v", llm.ErrLLMQuality, err)
	}
	return raw, nil
}

// JudgePairEquivalence pide la equivalencia binaria de un par (plan 042 F3c), con el
// esquema binario en format. Mismo camino que ReviewAnswer. El esquema le alcanza
// también al juez del dedupe, que usa esta llamada: solo le restringe la forma.
func (p *Provider) JudgePairEquivalence(ctx context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	schema := llm.VerdictSchema(llm.BinaryVerdicts).JSON()
	out, err := p.generateFormat(ctx, llm.CallJudgePair, llm.BuildPairEquivalencePrompt(req), p.temperatureFor(req.Temperature), schema)
	if err != nil {
		return llm.ReviewResult{}, err
	}
	return llm.DecodeVerdictOutput(out, "equivalencia")
}

// CheckCriterion pide el cumplimiento binario de un criterio (plan 042 F4b), con el
// esquema del criterio en format (verdict primero, HU-MINT.2). Mismo camino que
// ReviewAnswer.
func (p *Provider) CheckCriterion(ctx context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	schema := llm.CriterionVerdictSchema.JSON()
	out, err := p.generateFormat(ctx, llm.CallCheckCriterion, llm.BuildCriterionCheckPrompt(req), p.temperatureFor(req.Temperature), schema)
	if err != nil {
		return llm.ReviewResult{}, err
	}
	return llm.DecodeVerdictOutput(out, "criterio")
}

// ScoreRelevance puntúa la relevancia 0..1 de una candidata contra las ideas del job
// (plan 044 F2a, pasada 2 del reduce). Mismo camino que las demás llamadas: build prompt
// → generar → ExtractJSON → ParseRelevanceResult (valida forma y rango [0,1]). Una salida
// que no parsea o cae fuera de rango es error; el caller (RelevancePass) reintenta una vez
// y, si persiste, deja el score nil sin descartar la candidata (conservador). No está en
// el puerto llm.LLMProvider: la pasada la consume por una interfaz mínima propia (ISP).
func (p *Provider) ScoreRelevance(ctx context.Context, req llm.RelevanceRequest) (llm.RelevanceResult, error) {
	prompt := llm.BuildRelevancePrompt(req)
	out, err := p.generate(ctx, llm.CallScoreRelevance, prompt)
	if err != nil {
		return llm.RelevanceResult{}, err
	}
	rawJSON, err := llm.ExtractJSON(out)
	if err != nil {
		return llm.RelevanceResult{}, fmt.Errorf("%w: respuesta de relevancia no parseable: %v", llm.ErrLLMQuality, err)
	}
	res, err := llm.ParseRelevanceResult(rawJSON)
	if err != nil {
		return llm.RelevanceResult{}, fmt.Errorf("%w: %v", llm.ErrLLMQuality, err)
	}
	return res, nil
}

// ExtractIdeas descompone la respuesta del alumno en ideas atómicas (plan 045 F4),
// con IdeasSchema en format. Build prompt → generar → ExtractJSON → revalidar la forma
// {"ideas":[…]} (ParseExtractedIdeas). Una extracción que no parsea es un error de
// calidad; el caller decide el fallback a la respuesta cruda y lo marca.
func (p *Provider) ExtractIdeas(ctx context.Context, req llm.ExtractIdeasRequest) ([]string, error) {
	out, err := p.generateFormat(ctx, llm.CallExtractIdeas, llm.BuildExtractIdeasPrompt(req), p.temperature, llm.IdeasSchema.JSON())
	if err != nil {
		return nil, err
	}
	rawJSON, err := llm.ExtractJSON(out)
	if err != nil {
		return nil, fmt.Errorf("%w: respuesta de extracción de ideas no parseable: %v", llm.ErrLLMQuality, err)
	}
	return llm.ParseExtractedIdeas(rawJSON)
}

// DigestChunk ejecuta la llamada A ("leer") del pipeline material→evaluación (plan 043
// F3) en su forma "tarea partida" (digest_split.go): dos llamadas mínimas —A1 solo
// summary+topic, A2 solo ideas— ensambladas en el mismo DigestChunkResult del contrato.
// Medido 2026-07-19 con gemma4:e4b sobre las zonas duras del CONASET: la llamada única
// degeneraba el summary (66% válidos) y la partición lo rescata (97%) sin dañar el
// control, a ~+22% de latencia. El caller valida contra ChunkArtifactsV1, igual.
func (p *Provider) DigestChunk(ctx context.Context, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
	// Override opcional de temperatura (jitter del reintento por calidad, plan 043);
	// nil = temperatura por instancia (determinista). Aplica a AMBAS mitades, y con él
	// viaja la semilla fija del reintento.
	options := p.materialOptions(in.Temperature)

	// A1: summary encadenable + tema (la mitad que sostiene el pipeline, va primero).
	genS, err := p.generateWith(ctx, llm.CallDigestSummary, llm.BuildDigestSummaryPrompt(in), options, jsonFormat)
	if err != nil {
		// Transporte o HTTP: INFRA, sube SIN el sentinel de calidad. Excepciones: el 500
		// de repetición (ErrRepeatLimit) y el corte por longitud (ErrOutputCapped).
		return nil, err
	}
	rawS, err := llm.ExtractJSON(genS.text)
	if err != nil {
		// El modelo respondió, pero su salida no trae un objeto JSON usable: CALIDAD.
		return nil, fmt.Errorf("%w: digest A1: %v", llm.ErrLLMQuality, err)
	}
	summaryPart, err := llm.ParseDigestSummaryPart(rawS)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", llm.ErrLLMQuality, err)
	}

	// A2: solo las ideas del trozo.
	genI, err := p.generateWith(ctx, llm.CallDigestIdeas, llm.BuildDigestIdeasPrompt(in), options, jsonFormat)
	if err != nil {
		return nil, err
	}
	rawI, err := llm.ExtractJSON(genI.text)
	if err != nil {
		return nil, fmt.Errorf("%w: digest A2: %v", llm.ErrLLMQuality, err)
	}
	ideasPart, err := llm.ParseDigestIdeasPart(rawI)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", llm.ErrLLMQuality, err)
	}

	return llm.CombineDigestParts(summaryPart, ideasPart), nil
}

// ProposeQuestions ejecuta UNA llamada de «preguntar» (HU-WORKER.5): un tipo de pregunta,
// con su tipo de llamada (propose_<tipo>), su tope y su esquema. Mismo camino que antes:
// build prompt → generar → ExtractJSON → ParseCandidates. El caller consolida los cinco
// tipos; la forma la revalida el contrato en Go.
func (p *Provider) ProposeQuestions(ctx context.Context, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
	kind, ok := llm.ProposeCallKind(in.QuestionType)
	if !ok {
		return nil, fmt.Errorf("tipo de pregunta sin llamada de «preguntar»: %q", in.QuestionType)
	}
	// El esquema de su tipo viaja en format: Ollama restringe la forma al generar (D3).
	schema, err := llm.ProposeSchema(in.QuestionType)
	if err != nil {
		return nil, err
	}
	// Override opcional de temperatura (jitter del reintento por calidad de la fase B),
	// con la semilla fija del reintento.
	gen, err := p.generateWith(ctx, kind, llm.BuildProposeQuestionsPrompt(in), p.materialOptions(in.Temperature), schema)
	if err != nil {
		// Transporte o HTTP: INFRA, sube SIN el sentinel de calidad. Excepciones: el 500
		// de repetición (ErrRepeatLimit) y el corte por longitud (ErrOutputCapped).
		return nil, err
	}
	rawJSON, err := llm.ExtractJSON(gen.text)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", llm.ErrLLMQuality, err)
	}
	candidates, err := llm.ParseCandidates(rawJSON)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", llm.ErrLLMQuality, err)
	}
	return candidates, nil
}

// VerifyCandidate juzga UNA candidata ya consolidada (HU-WORKER.5, D2): si su respuesta
// marcada sale de las ideas del trozo. Esquema de veredicto en format y las opciones del
// material (el reintento de calidad trae temperatura y semilla). Una salida sin veredicto
// válido es un error de calidad; transporte y HTTP suben como INFRA.
func (p *Provider) VerifyCandidate(ctx context.Context, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
	gen, err := p.generateWith(ctx, llm.CallVerifyCandidate, llm.BuildVerifyCandidatePrompt(req), p.materialOptions(req.Temperature), llm.VerifySchema.JSON())
	if err != nil {
		return "", err
	}
	return llm.DecodeVerifyOutput(gen.text)
}

// generate ejecuta POST /api/generate con la temperatura por instancia del provider.
func (p *Provider) generate(ctx context.Context, kind llm.CallKind, prompt string) (string, error) {
	return p.generateFormat(ctx, kind, prompt, p.temperature, jsonFormat)
}

// materialOptions son las opciones de una llamada del material («leer» o «preguntar»):
// sin override, la temperatura del proveedor y nada más; con el override del reintento
// de calidad, esa temperatura y la semilla fija.
func (p *Provider) materialOptions(override *float64) generateOptions {
	if override == nil {
		return generateOptions{Temperature: p.temperature}
	}
	seed := materialRetrySeed
	return generateOptions{Temperature: *override, Seed: &seed}
}

// temperatureFor devuelve la temperatura de una llamada: la de la petición si viene
// (el reintento de una salida inválida) o la del proveedor.
func (p *Provider) temperatureFor(override *float64) float64 {
	if override != nil {
		return *override
	}
	return p.temperature
}

// generateFormat ejecuta POST /api/generate con una temperatura y un format
// explícitos ("json" o un JSON Schema) y devuelve el texto crudo del modelo.
func (p *Provider) generateFormat(ctx context.Context, kind llm.CallKind, prompt string, temperature float64, format json.RawMessage) (string, error) {
	gen, err := p.generateWith(ctx, kind, prompt, generateOptions{Temperature: temperature}, format)
	return gen.text, err
}

// generateWith ejecuta POST /api/generate con las opciones y el format dados. Un estado
// no 2xx es un error de infraestructura, salvo el 500 con que Ollama corta un bucle de
// repetición del modelo: ese sale como ErrRepeatLimit (calidad) con el mensaje original.
// Si Ollama corta por longitud (done_reason == "length"), sale como ErrOutputCapped
// (calidad) antes de parsear, incluso si el JSON quedara cerrado.
// Toda petición abierta deja su registro (kind dice para qué fue) antes de devolver nada.
func (p *Provider) generateWith(ctx context.Context, kind llm.CallKind, prompt string, options generateOptions, format json.RawMessage) (out generation, err error) {
	options.NumPredict = outputCapFor(p.outputCaps, kind)
	reqBody := generateRequest{
		Model:     p.model,
		Prompt:    prompt,
		Stream:    false,
		Format:    format,
		Think:     false,
		Options:   &options,
		KeepAlive: keepAliveValue(p.keepAlive),
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return generation{}, fmt.Errorf("marshaling ollama request: %w", err)
	}

	url := p.baseURL + "/api/generate"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return generation{}, fmt.Errorf("creating ollama request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	// The turn is asked here, with the request built and not yet open: the client
	// timeout only counts the inference, never the wait (HU-IA.10).
	release, err := p.limiter.Acquire(ctx)
	if err != nil {
		return generation{}, fmt.Errorf("ollama request not sent: %w", err)
	}
	defer release()

	// Pre-load inside the turn and outside the call's trace/timeout; a pre-load
	// error is logged and does not abort the generation call.
	_ = p.ensureLoadedHeld(ctx)

	// The record runs inside the turn and before any return, errors included; its
	// clock starts after the wait and after any model pre-load.
	trace := newCallTrace(kind, p.model, options.Temperature)
	defer func() { out.call = trace.emit(p.onCall) }()

	ctxAliveBeforeDo := ctx.Err() == nil
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		trace.failed(0, llm.CallErrorTransport)
		kickReadiness(p.readiness, ctx)
		p.recordTransportTimeout(ctxAliveBeforeDo, err)
		return generation{}, fmt.Errorf("ollama request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		trace.failed(resp.StatusCode, llm.CallErrorTransport)
		kickReadiness(p.readiness, ctx)
		p.recordTransportTimeout(ctxAliveBeforeDo, err)
		return generation{}, fmt.Errorf("reading ollama response: %w", err)
	}
	p.timedOutInARow.Store(0)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && p.loaded != nil {
		p.loaded.Mark(p.model)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		text := strings.TrimSpace(string(body))
		trace.failed(resp.StatusCode, statusErrorKind(resp.StatusCode, text))
		if resp.StatusCode == http.StatusInternalServerError && strings.Contains(text, repeatLimitBody) {
			return generation{}, fmt.Errorf("%w: ollama returned status %d: %s", ErrRepeatLimit, resp.StatusCode, text)
		}
		return generation{}, fmt.Errorf("ollama returned status %d: %s", resp.StatusCode, text)
	}

	var gr generateResponse
	if err := json.Unmarshal(body, &gr); err != nil {
		trace.failed(resp.StatusCode, llm.CallErrorDecode)
		return generation{}, fmt.Errorf("parsing ollama response: %w", err)
	}
	trace.answered(resp.StatusCode, gr)
	if gr.DoneReason == "length" {
		if options.NumPredict != nil {
			return generation{}, fmt.Errorf("%w: salida cortada por el tope de %d tokens (eval_count=%d)", ErrOutputCapped, *options.NumPredict, gr.EvalCount)
		}
		return generation{}, fmt.Errorf("%w: salida cortada por longitud sin tope explícito (eval_count=%d)", ErrOutputCapped, gr.EvalCount)
	}
	return generation{text: gr.Response}, nil
}

// kickReadiness adelanta la sonda local solo si el fallo ocurrió sin cancelación de ctx.
func kickReadiness(k ReadinessKicker, ctx context.Context) {
	if k != nil && ctx.Err() == nil {
		k.Kick()
	}
}

func (p *Provider) recordTransportTimeout(ctxAliveBeforeDo bool, err error) {
	if ctxAliveBeforeDo && !errors.Is(err, context.Canceled) && (errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err)) {
		p.timedOutInARow.Add(1)
	}
}

func isNetTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
