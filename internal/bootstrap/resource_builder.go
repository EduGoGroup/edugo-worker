package bootstrap

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/EduGoGroup/edugo-shared/lifecycle"
	"github.com/EduGoGroup/edugo-shared/logger"
	rabbit "github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	sharedMetrics "github.com/EduGoGroup/edugo-shared/metrics"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/client"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/health"
	httpInfra "github.com/EduGoGroup/edugo-worker/internal/infrastructure/http"
	workermetrics "github.com/EduGoGroup/edugo-worker/internal/infrastructure/metrics"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/nlp"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	llmapi "github.com/EduGoGroup/edugo-worker/internal/llm/api"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	amqp "github.com/rabbitmq/amqp091-go"
)

// Resources contiene todos los recursos inicializados para el worker
type Resources struct {
	Logger                 logger.Logger
	RabbitMQConn           *rabbit.Connection
	RabbitMQChannel        *amqp.Channel
	AuthClient             *client.AuthClient
	SettingsClient         *m2m.SettingsClient
	LearningClient         *m2m.LearningClient
	LearningPrepClient     *m2m.LearningPrepClient
	LearningPipelineClient *m2m.LearningPipelineClient
	LearningRescueClient   *m2m.LearningRescueClient
	Hosts                  map[string]*HostRuntime
	LifecycleManager       *lifecycle.Manager
	ProcessorRegistry      *processor.Registry
	MetricsServer          *httpInfra.MetricsServer
	HealthChecker          *health.Checker
	SharedMetrics          *sharedMetrics.Metrics
}

// AnyAssignedHostPaused reports whether any active inference host currently has a closed readiness gate.
func (r *Resources) AnyAssignedHostPaused() bool {
	if r == nil {
		return false
	}
	for _, h := range r.Hosts {
		if h != nil && h.Gate != nil && !h.Gate.IsOpen() {
			return true
		}
	}
	return false
}

// ResourceBuilder construye Resources de forma incremental usando el patrón Builder
type ResourceBuilder struct {
	config *config.Config
	ctx    context.Context

	// Recursos de infraestructura base
	logger           logger.Logger
	rabbitSharedConn *rabbit.Connection
	rabbitConn       *amqp.Connection
	rabbitChannel    *amqp.Channel

	// Servicios de infraestructura externa
	pdfExtractor pdf.Extractor
	nlpClient    nlp.Client

	// Recursos de aplicación
	authClient             *client.AuthClient
	settingsClient         *m2m.SettingsClient
	learningClient         *m2m.LearningClient
	learningPrepClient     *m2m.LearningPrepClient
	learningPipelineClient *m2m.LearningPipelineClient
	learningRescueClient   *m2m.LearningRescueClient
	policy                 *policy.Policy
	hostRuntimes           map[string]*HostRuntime
	genExecutors           map[string]*ollama.Provider
	embedExecutors         map[string]*ollama.EmbedProvider
	lanes                  map[string]LaneExecutors
	apiProvider            llm.LLMProvider
	apiTurns               *inferencecap.Limiter
	newGateTicker          func(time.Duration) readiness.Ticker
	processorRegistry      *processor.Registry
	metricsServer          *httpInfra.MetricsServer
	healthChecker          *health.Checker
	sharedMetrics          *sharedMetrics.Metrics

	// Lifecycle
	lifecycleManager *lifecycle.Manager
	cleanupFuncs     []func() error

	// Control de errores
	err error
}

// NewResourceBuilder crea un nuevo builder de recursos
func NewResourceBuilder(ctx context.Context, cfg *config.Config) *ResourceBuilder {
	return &ResourceBuilder{
		config:       cfg,
		ctx:          ctx,
		cleanupFuncs: make([]func() error, 0),
	}
}

// WithLogger configura el logger (debe ser llamado primero)
func (b *ResourceBuilder) WithLogger() *ResourceBuilder {
	if b.err != nil {
		return b
	}

	// Crear logger usando shared/logger (slog centralizado)
	slogLogger := logger.NewSlogProvider(logger.SlogConfig{
		Level:   b.config.Logging.Level,
		Format:  b.config.Logging.Format,
		Service: "edugo-worker",
		Env:     b.config.Logging.Env,
		Version: b.config.Logging.Version,
	})
	b.logger = logger.NewSlogAdapter(slogLogger)

	// Registrar cleanup
	b.addCleanup(func() error {
		b.logger.Info("syncing logger")
		return b.logger.Sync()
	})

	b.logger.Info("Logger initialized successfully")
	return b
}

// WithSharedMetrics configura el facade de métricas centralizado (shared/metrics).
// Es complementario al servidor Prometheus existente (internal/infrastructure/metrics).
func (b *ResourceBuilder) WithSharedMetrics() *ResourceBuilder {
	if b.err != nil {
		return b
	}

	b.sharedMetrics = sharedMetrics.New("edugo-worker")

	if b.logger != nil {
		b.logger.Info("shared metrics facade initialized", "service", "edugo-worker")
	}

	return b
}

// WithRabbitMQ configura la conexión a RabbitMQ usando el wrapper compartido
func (b *ResourceBuilder) WithRabbitMQ() *ResourceBuilder {
	if b.err != nil {
		return b
	}

	if b.logger == nil {
		b.err = fmt.Errorf("logger required before RabbitMQ")
		return b
	}

	b.logger.Info("connecting to RabbitMQ")

	// Crear conexión usando el wrapper compartido que gestiona conexión + canal
	rabbitConn, err := rabbit.Connect(b.config.Messaging.RabbitMQ.URL)
	if err != nil {
		b.err = fmt.Errorf("failed to connect to RabbitMQ: %w", err)
		return b
	}

	// Guardar referencias: derivamos las raw desde el wrapper compartido
	b.rabbitSharedConn = rabbitConn
	b.rabbitConn = rabbitConn.GetConnection()
	b.rabbitChannel = rabbitConn.GetChannel()

	// Registrar cleanup: cerrar el wrapper compartido cierra canal + conexión
	b.addCleanup(func() error {
		b.logger.Info("closing RabbitMQ connection")
		if err := b.rabbitSharedConn.Close(); err != nil {
			return fmt.Errorf("failed to close RabbitMQ: %w", err)
		}
		return nil
	})

	b.logger.Info("✅ RabbitMQ connected successfully")
	return b
}

// WithAuthClient configura el cliente de autenticación
func (b *ResourceBuilder) WithAuthClient() *ResourceBuilder {
	if b.err != nil {
		return b
	}

	apiIdentityCfg := b.config.GetAPIIdentityConfigWithDefaults()
	b.authClient = client.NewAuthClient(client.AuthClientConfig{
		BaseURL:      apiIdentityCfg.BaseURL,
		Timeout:      apiIdentityCfg.Timeout,
		CacheTTL:     apiIdentityCfg.CacheTTL,
		CacheEnabled: apiIdentityCfg.CacheEnabled,
		MaxBulkSize:  apiIdentityCfg.MaxBulkSize,
	})

	if b.logger != nil {
		b.logger.Info("✅ AuthClient initialized successfully",
			"base_url", apiIdentityCfg.BaseURL,
			"cache_enabled", apiIdentityCfg.CacheEnabled,
		)
	}

	return b
}

// WithM2MClients configura los clientes máquina-a-máquina del worker (plan 039
// F4, D-039.7): el provider de service JWT (HS256) + el cliente de lectura de
// settings hacia academic (con caché TTL corta) + el stub de learning (lo llena
// el plan 040). No hace llamadas de red: solo construye. Un Secret vacío no
// impide el arranque (academic rechazará el token si se usa sin secret).
func (b *ResourceBuilder) WithM2MClients() *ResourceBuilder {
	if b.err != nil {
		return b
	}
	if b.logger == nil {
		b.err = fmt.Errorf("logger required before M2M clients")
		return b
	}

	jwtCfg := b.config.GetServiceJWTConfigWithDefaults()
	academicCfg := b.config.GetAPIAcademicConfigWithDefaults()
	learningCfg := b.config.GetAPILearningConfigWithDefaults()

	// Token provider hacia academic (audience/scope de settings).
	academicToken, err := m2m.NewServiceTokenProvider(m2m.ServiceTokenConfig{
		Secret:   jwtCfg.Secret,
		Issuer:   jwtCfg.Issuer,
		Audience: jwtCfg.Audience,
		ClientID: jwtCfg.ClientID,
		Scopes:   []string{"schools.settings.read"},
		TTL:      jwtCfg.TTL,
	})
	if err != nil {
		b.err = fmt.Errorf("failed to create academic service token provider: %w", err)
		return b
	}

	// Token provider hacia learning: distinta audience (edugo-api-learning) y scope
	// (attempts.review). El audience va en el token, así que necesita su propia
	// instancia; comparte secret/issuer/clientID/TTL con el de academic.
	learningToken, err := m2m.NewServiceTokenProvider(m2m.ServiceTokenConfig{
		Secret:   jwtCfg.Secret,
		Issuer:   jwtCfg.Issuer,
		Audience: audienceLearning,
		ClientID: jwtCfg.ClientID,
		Scopes:   []string{scopeAttemptsReview},
		TTL:      jwtCfg.TTL,
	})
	if err != nil {
		b.err = fmt.Errorf("failed to create learning service token provider: %w", err)
		return b
	}

	b.settingsClient = m2m.NewSettingsClient(m2m.SettingsClientConfig{
		BaseURL:       academicCfg.BaseURL,
		Timeout:       academicCfg.Timeout,
		CacheTTL:      academicCfg.CacheTTL,
		TokenProvider: academicToken,
	})

	b.learningClient = m2m.NewLearningClient(m2m.LearningClientConfig{
		BaseURL:       learningCfg.BaseURL,
		Timeout:       learningCfg.Timeout,
		TokenProvider: learningToken,
	})

	// Token provider del carril de PREPARACIÓN (plan 042 F2): misma audience
	// (edugo-api-learning) pero scope propio (questions.prep) — un scope por riel
	// (SOLID). El handler de prep en learning valida este scope, distinto del de
	// revisión; por eso necesita su propia instancia de token.
	prepToken, err := m2m.NewServiceTokenProvider(m2m.ServiceTokenConfig{
		Secret:   jwtCfg.Secret,
		Issuer:   jwtCfg.Issuer,
		Audience: audienceLearning,
		ClientID: jwtCfg.ClientID,
		Scopes:   []string{scopeQuestionsPrep},
		TTL:      jwtCfg.TTL,
	})
	if err != nil {
		b.err = fmt.Errorf("failed to create learning prep service token provider: %w", err)
		return b
	}

	b.learningPrepClient = m2m.NewLearningPrepClient(m2m.LearningPrepClientConfig{
		BaseURL:       learningCfg.BaseURL,
		Timeout:       learningCfg.Timeout,
		TokenProvider: prepToken,
	})

	// Token provider del carril de MATERIALES (plan 043 F2): misma audience
	// (edugo-api-learning), scope propio (materials.pipeline). El handler del pipeline
	// en learning valida este scope, distinto de revisión/preparación; por eso su
	// propia instancia de token.
	pipelineToken, err := m2m.NewServiceTokenProvider(m2m.ServiceTokenConfig{
		Secret:   jwtCfg.Secret,
		Issuer:   jwtCfg.Issuer,
		Audience: audienceLearning,
		ClientID: jwtCfg.ClientID,
		Scopes:   []string{scopeMaterialsPipeline},
		TTL:      jwtCfg.TTL,
	})
	if err != nil {
		b.err = fmt.Errorf("failed to create learning pipeline service token provider: %w", err)
		return b
	}

	b.learningPipelineClient = m2m.NewLearningPipelineClient(m2m.LearningPipelineClientConfig{
		BaseURL:       learningCfg.BaseURL,
		Timeout:       learningCfg.Timeout,
		TokenProvider: pipelineToken,
	})

	// Token provider del RESCATE de lo fallado (HU-IA.6): misma audience, scope propio
	// (ai_failures.rescue), como los otros tres carriles. El cliente lleva su propio
	// timeout: el primer barrido es retroactivo y puede tardar más que una lectura.
	rescueToken, err := m2m.NewServiceTokenProvider(m2m.ServiceTokenConfig{
		Secret:   jwtCfg.Secret,
		Issuer:   jwtCfg.Issuer,
		Audience: audienceLearning,
		ClientID: jwtCfg.ClientID,
		Scopes:   []string{scopeAIFailuresRescue},
		TTL:      jwtCfg.TTL,
	})
	if err != nil {
		b.err = fmt.Errorf("failed to create learning rescue service token provider: %w", err)
		return b
	}

	b.learningRescueClient = m2m.NewLearningRescueClient(m2m.LearningRescueClientConfig{
		BaseURL:       learningCfg.BaseURL,
		Timeout:       rescueClientTimeout,
		TokenProvider: rescueToken,
	})

	b.logger.Info("✅ M2M clients initialized",
		"academic_base_url", academicCfg.BaseURL,
		"academic_audience", jwtCfg.Audience,
		"learning_base_url", learningCfg.BaseURL,
		"learning_audience", audienceLearning,
		"secret_present", jwtCfg.Secret != "",
	)
	return b
}

// Contrato M2M hacia learning: la audience es común, pero cada riel mintea su token
// con su propio scope (revisión: plan 040 F2; preparación: plan 042 F2).
const (
	audienceLearning       = "edugo-api-learning"
	scopeAttemptsReview    = "attempts.review"
	scopeQuestionsPrep     = "questions.prep"
	scopeMaterialsPipeline = "materials.pipeline"
	scopeAIFailuresRescue  = "ai_failures.rescue"
)

// rescueClientTimeout es el tope de cada llamada del rescate (aviso o barrido).
const rescueClientTimeout = 30 * time.Second

// WithLLMProvider construye el provider LLM por API y su limitador de concurrencia;
// la config se inyecta al constructor (el provider NUNCA lee env).
func (b *ResourceBuilder) WithLLMProvider() *ResourceBuilder {
	if b.err != nil {
		return b
	}
	if b.logger == nil {
		b.err = fmt.Errorf("logger required before LLM provider")
		return b
	}

	llmCfg := b.config.GetLLMConfigWithDefaults()
	b.apiTurns = inferencecap.New("api", llmCfg.API.EffectiveMaxInFlight(), b.observeInferenceWait)
	if apiProvider, err := buildAPIProvider(llmCfg.API, b.apiTurns); err != nil {
		b.logger.Warn("provider LLM por API no disponible (mode=api fallará hasta corregir config)",
			"error", err.Error(), "api_provider", llmCfg.API.Provider)
		b.apiProvider = nil
	} else {
		b.apiProvider = apiProvider
	}

	b.logger.Info("✅ Provider LLM por API configurado",
		"api_provider", llmCfg.API.Provider,
		"api_available", b.apiProvider != nil,
		"api_max_in_flight", b.apiTurns.Capacity(),
	)
	return b
}

// buildAPIProvider construye el provider por API a demanda (plan 040/041 lo usa
// cuando la política de una escuela pide modo "api"). Se expone para no atar el
// import del paquete api solo al harness. Devuelve error si la config no permite
// construirlo (proveedor no soportado, etc.). Sin tope de inferencias: quien lo llama
// desde fuera del worker es un flujo en serie.
func BuildAPIProvider(cfg config.LLMAPIConfig) (llm.LLMProvider, error) {
	return buildAPIProvider(cfg, nil)
}

// slowInferenceWait is the wait from which a per-call turn is logged at Info.
const slowInferenceWait = 30 * time.Second

// observeInferenceWait records every granted inference turn (HU-IA.10): the histogram
// always; the log only for per-call turns (material, preparation, embeddings), at Debug
// or at Info when the wait was long. The review logs its own message turn.
func (b *ResourceBuilder) observeInferenceWait(w inferencecap.Wait) {
	workermetrics.RecordInferenceWait(w.Limiter, w.Duration.Seconds())
	if w.Message {
		return
	}
	if w.Duration > slowInferenceWait {
		b.logger.Info("turno de inferencia por llamada tras una espera larga",
			"limiter", w.Limiter, "wait_ms", w.Duration.Milliseconds())
		return
	}
	b.logger.Debug("turno de inferencia por llamada", "limiter", w.Limiter, "wait_ms", w.Duration.Milliseconds())
}

// buildAPIProvider builds the API provider with its inference cap (nil is "no cap").
func buildAPIProvider(cfg config.LLMAPIConfig, limiter *inferencecap.Limiter) (llm.LLMProvider, error) {
	return llmapi.New(llmapi.Config{
		Limiter:   limiter,
		Provider:  cfg.Provider,
		APIKey:    cfg.APIKey,
		Model:     cfg.Model,
		BaseURL:   cfg.BaseURL,
		Timeout:   cfg.Timeout,
		MaxTokens: cfg.MaxTokens,
	})
}

// WithInfrastructure configura los servicios de infraestructura externa (PDF, NLP).
//
// El storage (S3/MinIO) se retiró del bootstrap (bug 0040): ningún processor lo
// consume tras la dieta del plan 037 y su validación de bucket (HeadBucket) mataba
// el arranque sin MinIO local. El worker es orquestador M2M (D-037/D-040.8); si un
// carril futuro necesita acceso directo a storage, el plan 041 lo reintroduce.
func (b *ResourceBuilder) WithInfrastructure() *ResourceBuilder {
	if b.err != nil {
		return b
	}

	if b.logger == nil {
		b.err = fmt.Errorf("logger required before infrastructure")
		return b
	}

	b.logger.Info("initializing infrastructure services")

	// Crear factory
	factory := infrastructure.NewFactory(*b.config, b.logger)

	// Crear extractor PDF
	pdfExtractor, err := factory.CreatePDFExtractor()
	if err != nil {
		b.err = fmt.Errorf("failed to create PDF extractor: %w", err)
		return b
	}
	b.pdfExtractor = pdfExtractor

	// Crear cliente NLP
	nlpClient, err := factory.CreateNLPClient()
	if err != nil {
		b.err = fmt.Errorf("failed to create NLP client: %w", err)
		return b
	}
	b.nlpClient = nlpClient

	b.logger.Info("✅ Infrastructure services initialized successfully")
	return b
}

// WithProcessors crea el registry de processors y registra los del carril LLM.
//
// Plan 040 (F1): el registry deja de estar vacío. Se registra el primer processor
// post-dieta —AttemptReviewProcessor (event_type attempt.review_requested)— que lee
// la política de la escuela vía SettingsClient y corta-circuito si la revisión está
// apagada. Requiere que WithM2MClients haya corrido antes (settingsClient listo).
func (b *ResourceBuilder) WithProcessors() *ResourceBuilder {
	if b.err != nil {
		return b
	}

	if b.logger == nil {
		b.err = fmt.Errorf("logger required before processors")
		return b
	}
	if b.settingsClient == nil {
		b.err = fmt.Errorf("settings client required before processors (call WithM2MClients first)")
		return b
	}
	if b.learningClient == nil {
		b.err = fmt.Errorf("learning client required before processors (call WithM2MClients first)")
		return b
	}
	if b.learningPrepClient == nil {
		b.err = fmt.Errorf("learning prep client required before processors (call WithM2MClients first)")
		return b
	}
	if b.learningRescueClient == nil {
		b.err = fmt.Errorf("learning rescue client required before processors (call WithM2MClients first)")
		return b
	}
	if len(b.lanes) == 0 {
		b.err = fmt.Errorf("executors required before processors (call WithExecutors first)")
		return b
	}
	// Carril de materiales (plan 043 F3c): deps propias del riel.
	if b.learningPipelineClient == nil {
		b.err = fmt.Errorf("learning pipeline client required before processors (call WithM2MClients first)")
		return b
	}
	if b.pdfExtractor == nil {
		b.err = fmt.Errorf("PDF extractor required before processors (call WithInfrastructure first)")
		return b
	}

	reviewLane, err := b.Lane("review")
	if err != nil || reviewLane.Generate == nil || reviewLane.Host == nil {
		b.err = fmt.Errorf("review lane executors required before processors (call WithExecutors first)")
		return b
	}
	prepLane, err := b.Lane("prep")
	if err != nil || prepLane.Generate == nil {
		b.err = fmt.Errorf("prep lane executors required before processors (call WithExecutors first)")
		return b
	}
	materialLane, err := b.Lane("material")
	if err != nil || materialLane.Generate == nil || materialLane.Embed == nil {
		b.err = fmt.Errorf("material lane executors required before processors (call WithExecutors first)")
		return b
	}

	reviewProviders := map[string]llm.LLMProvider{"local": reviewLane.Generate}
	reviewTurns := map[string]*inferencecap.Limiter{"local": reviewLane.Host.Turns}
	prepProviders := map[string]llm.LLMProvider{"local": prepLane.Generate}
	if b.apiProvider != nil {
		reviewProviders["api"] = b.apiProvider
		prepProviders["api"] = b.apiProvider
	}
	if b.apiTurns != nil {
		reviewTurns["api"] = b.apiTurns
	}

	b.processorRegistry = processor.NewRegistry(b.logger)
	b.processorRegistry.Register(processor.NewAttemptReviewProcessor(
		b.settingsClient, b.learningClient, reviewProviders, b.logger).WithInferenceTurns(reviewTurns).
		WithFailureReporter(b.learningRescueClient))
	// Carril de preparación (plan 042 F2): comparte registry (enruta por event_type),
	// pero consume su propia cola (canal por riel, main.go arranca su consumer).
	b.processorRegistry.Register(processor.NewQuestionPrepProcessor(
		b.settingsClient, b.learningPrepClient, prepProviders, b.logger).
		WithFailureReporter(b.learningRescueClient))

	// Carril material→evaluación (plan 043 F3c): compone la fase 0 determinista + el loop
	// de fase 1 (LLM local). Los parámetros de descarga/porcionado vienen de la config del
	// riel (F2); la descarga es m2m.DownloadFile (sin estado).
	mpCfg := b.config.GetMaterialPipelineConfigWithDefaults()
	chunkCfg := chunking.Config{
		TargetWords:         mpCfg.ChunkTargetWords,
		MaxWords:            mpCfg.ChunkMaxWords,
		MinWords:            mpCfg.ChunkMinWords,
		MergeThresholdWords: mpCfg.ChunkMergeThresholdWords,
	}
	// Fase 2 del carril (reduce, plan 044 F3c): las cuatro pasadas destilan las candidatas
	// sobregeneradas de la fase 1 hasta el draft. Se cablean con Resources —embedder,
	// providers local/api, cliente M2M, config del riel— y se inyectan al processor.
	reduceDeps, ok := b.buildReduceDeps(materialLane, mpCfg)
	if !ok {
		return b // b.err ya fijado por buildReduceDeps
	}
	b.processorRegistry.Register(processor.NewMaterialPipelineProcessor(
		b.settingsClient,
		b.learningPipelineClient,
		materialLane.Generate,
		b.pdfExtractor,
		m2m.DownloadFile,
		chunkCfg,
		mpCfg.DownloadMaxBytes,
		reduceDeps,
		b.logger,
	))

	b.logger.Info("✅ Processor registry initialized (carriles revisión 040 + preparación 042 + materiales 043/044)",
		"count", b.processorRegistry.Count())
	return b
}

// relevanceScorer es el subconjunto de un provider LLM que puntúa relevancia (pasada 2
// del reduce, D-044.3). NO está en llm.LLMProvider (es propio del carril 044); los
// providers concretos (ollama/api) lo satisfacen. Se asserta desde el mapa de providers
// —cuyo tipo estático es llm.LLMProvider, sin ScoreRelevance— para pasarlo a la pasada 2.
type relevanceScorer interface {
	ScoreRelevance(ctx context.Context, req llm.RelevanceRequest) (llm.RelevanceResult, error)
}

// cachingChunkTextResolver envuelve GetChunkText con una caché en memoria por chunk_id
// para no re-pedir el mismo trozo dentro de una corrida del reduce (varias candidatas
// nacen del mismo chunk y comparten su texto). El candado verbatim local_only (D-044.4,
// solo activo en RelevanceMode="api") es su único consumidor: en el default local la
// caché nunca se puebla. Los chunk_id son únicos por material, así que reusar el resolver
// entre jobs no mezcla textos; la caché no se vacía por job (aceptable: solo crece en
// modo api, opt-in). Seguro para uso concurrente.
type cachingChunkTextResolver struct {
	client *m2m.LearningPipelineClient
	mu     sync.Mutex
	cache  map[string]string
}

func (r *cachingChunkTextResolver) ChunkText(ctx context.Context, chunkID string) (string, error) {
	r.mu.Lock()
	if text, ok := r.cache[chunkID]; ok {
		r.mu.Unlock()
		return text, nil
	}
	r.mu.Unlock()

	text, err := r.client.GetChunkText(ctx, chunkID)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	r.cache[chunkID] = text
	r.mu.Unlock()
	return text, nil
}

// buildReduceDeps construye las cuatro pasadas del reduce (fase 2) con las dependencias ya
// inicializadas: el cliente M2M del carril como store/ideas, el embedder para el dedupe,
// los providers LLM para el juez de equivalencia (dedupe) y de relevancia, y la config del
// riel. Respeta el candado ADR 0036 §4 / D-044.4: el juez del dedupe es SIEMPRE local (la
// pasada 1 no evalúa el candado verbatim, así que jamás sale por API); la relevancia recibe
// local + api (opcional) y decide por candidata (IsLocalOnly manda). Devuelve ok=false y
// fija b.err si el provider local no expone ScoreRelevance.
func (b *ResourceBuilder) buildReduceDeps(materialLane LaneExecutors, mpCfg config.MaterialPipelineConfig) (processor.ReduceDeps, bool) {
	var localScorer relevanceScorer = materialLane.Generate
	// El provider por API es opcional (RelevanceMode="api"); si falta o no puntúa, la
	// relevancia cae a local por candidata sin romper el carril.
	var apiScorer relevanceScorer
	if b.apiProvider != nil {
		if s, ok := b.apiProvider.(relevanceScorer); ok {
			apiScorer = s
		} else {
			b.logger.Warn("provider LLM por API no implementa ScoreRelevance; relevancia mode=api caerá a local")
		}
	}

	chunkResolver := &cachingChunkTextResolver{client: b.learningPipelineClient, cache: map[string]string{}}

	dedupeCfg := reduce.Config{DupHigh: mpCfg.DedupeHigh, DupLow: mpCfg.DedupeLow}
	relevanceCfg := reduce.RelevanceConfig{
		RelevanceMin:      mpCfg.RelevanceMin,
		Mode:              mpCfg.RelevanceMode,
		VerbatimMaxWords:  mpCfg.VerbatimMaxWords,
		RelevanceMaxIdeas: mpCfg.RelevanceMaxIdeas,
	}

	return processor.ReduceDeps{
		// Juez del dedupe = local por código (candado D-044.4): la pasada 1 no filtra verbatim.
		Dedupe:                 reduce.NewDedupePass(b.learningPipelineClient, materialLane.Embed, materialLane.Generate, dedupeCfg, b.logger),
		Relevance:              reduce.NewRelevancePass(b.learningPipelineClient, localScorer, apiScorer, chunkResolver, relevanceCfg, b.logger),
		Quality:                reduce.NewQualityPass(b.learningPipelineClient, b.logger),
		Selection:              reduce.NewSelectionPass(b.learningPipelineClient, b.learningPipelineClient, b.logger),
		TargetQuestionsDefault: mpCfg.TargetQuestionsDefault,
	}, true
}

// WithHealthChecks configura los health checks para las dependencias
func (b *ResourceBuilder) WithHealthChecks() *ResourceBuilder {
	if b.err != nil {
		return b
	}

	if b.logger == nil {
		b.err = fmt.Errorf("logger required before health checks")
		return b
	}

	b.logger.Info("initializing health checks")

	// Crear checker
	checker := health.NewChecker()

	// Obtener configuración de health checks con valores por defecto
	healthConfig := b.config.GetHealthConfigWithDefaults()

	// Registrar health check de RabbitMQ si está disponible
	if b.rabbitChannel != nil {
		rabbitCheck := health.NewRabbitMQCheck(b.rabbitChannel, healthConfig.Timeouts.RabbitMQ)
		checker.Register(rabbitCheck)
		b.logger.Info("registered RabbitMQ health check")
	}

	// Guardar referencia
	b.healthChecker = checker

	b.logger.Info("✅ Health checks initialized successfully")
	return b
}

// WithMetricsServer configura el servidor HTTP de métricas Prometheus
func (b *ResourceBuilder) WithMetricsServer() *ResourceBuilder {
	if b.err != nil {
		return b
	}

	if b.logger == nil {
		b.err = fmt.Errorf("logger required before metrics server")
		return b
	}

	// Obtener configuración con valores por defecto
	metricsCfg := b.config.GetMetricsConfigWithDefaults()

	// Si las métricas no están habilitadas, retornar sin hacer nada
	if !metricsCfg.Enabled {
		b.logger.Info("metrics server disabled")
		return b
	}

	b.logger.Info("initializing metrics server", "port", metricsCfg.Port)

	// Crear servidor de métricas con health checker si está disponible
	var metricsServer *httpInfra.MetricsServer
	if b.healthChecker != nil {
		metricsServer = httpInfra.NewMetricsServerWithConfig(httpInfra.MetricsServerConfig{
			Port:          metricsCfg.Port,
			HealthChecker: b.healthChecker,
		})
		b.logger.Info("metrics server configured with health endpoints")
	} else {
		metricsServer = httpInfra.NewMetricsServer(metricsCfg.Port)
	}

	// Iniciar servidor en goroutine
	go func() {
		b.logger.Info("starting metrics server", "port", metricsCfg.Port)
		if err := metricsServer.Start(); err != nil {
			b.logger.Error("metrics server error", "error", err.Error())
		}
	}()

	// Guardar referencia
	b.metricsServer = metricsServer

	// Registrar cleanup
	b.addCleanup(func() error {
		b.logger.Info("shutting down metrics server")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return b.metricsServer.Shutdown(ctx)
	})

	b.logger.Info("✅ Metrics server initialized successfully", "endpoint", fmt.Sprintf("http://localhost:%d/metrics", metricsCfg.Port))
	return b
}

// Build construye y retorna Resources con su función de cleanup
func (b *ResourceBuilder) Build() (*Resources, func() error, error) {
	// Verificar si hubo errores durante la construcción
	if b.err != nil {
		// Ejecutar cleanup de recursos parcialmente inicializados
		if cleanupErr := b.cleanup(); cleanupErr != nil {
			// Log cleanup error pero retornar el error original
			return nil, nil, fmt.Errorf("%w (cleanup also failed: %v)", b.err, cleanupErr)
		}
		return nil, nil, b.err
	}

	// Verificar que todos los recursos requeridos están inicializados
	if b.logger == nil {
		return nil, nil, fmt.Errorf("logger is required")
	}

	// Crear lifecycle manager con logger
	b.lifecycleManager = lifecycle.NewManager(b.logger)

	// Construir Resources
	resources := &Resources{
		Logger:                 b.logger,
		RabbitMQConn:           b.rabbitSharedConn,
		RabbitMQChannel:        b.rabbitChannel,
		AuthClient:             b.authClient,
		SettingsClient:         b.settingsClient,
		LearningClient:         b.learningClient,
		LearningPrepClient:     b.learningPrepClient,
		LearningPipelineClient: b.learningPipelineClient,
		LearningRescueClient:   b.learningRescueClient,
		Hosts:                  b.hostRuntimes,
		LifecycleManager:       b.lifecycleManager,
		ProcessorRegistry:      b.processorRegistry,
		MetricsServer:          b.metricsServer,
		HealthChecker:          b.healthChecker,
		SharedMetrics:          b.sharedMetrics,
	}

	// Crear función de cleanup
	cleanup := func() error {
		return b.cleanup()
	}

	b.logger.Info("✅ All resources initialized successfully")
	return resources, cleanup, nil
}

// addCleanup registra una función de cleanup
// Los cleanups se agregan al inicio para ejecutar en orden inverso (LIFO)
func (b *ResourceBuilder) addCleanup(fn func() error) {
	b.cleanupFuncs = append([]func() error{fn}, b.cleanupFuncs...)
}

// cleanup ejecuta todas las funciones de cleanup en orden LIFO
func (b *ResourceBuilder) cleanup() error {
	if b.logger != nil {
		b.logger.Info("starting resource cleanup")
	}

	var errors []error

	// Ejecutar cleanups en orden (LIFO - último creado, primero cerrado)
	for i, cleanupFn := range b.cleanupFuncs {
		if err := cleanupFn(); err != nil {
			errors = append(errors, fmt.Errorf("cleanup %d failed: %w", i, err))
		}
	}

	if len(errors) > 0 {
		errMsg := fmt.Sprintf("cleanup had %d errors", len(errors))
		if b.logger != nil {
			for _, err := range errors {
				b.logger.Error("cleanup error", "error", err.Error())
			}
			b.logger.Error(errMsg)
		}
		return fmt.Errorf("%s: %v", errMsg, errors)
	}

	if b.logger != nil {
		b.logger.Info("✅ Resource cleanup completed successfully")
	}

	return nil
}
