package config

import (
	"fmt"
	"time"

	rabbit "github.com/EduGoGroup/edugo-shared/messaging/rabbit"
)

type Config struct {
	Messaging        MessagingConfig        `mapstructure:"messaging"`
	Logging          LoggingConfig          `mapstructure:"logging"`
	APIIdentity      APIIdentityConfig      `mapstructure:"api_identity"`
	APIAcademic      APIAcademicConfig      `mapstructure:"api_academic"`
	APILearning      APILearningConfig      `mapstructure:"api_learning"`
	MaterialPipeline MaterialPipelineConfig `mapstructure:"material_pipeline"`
	ServiceJWT       ServiceJWTConfig       `mapstructure:"service_jwt"`
	LLM              LLMConfig              `mapstructure:"llm"`
	Metrics          MetricsConfig          `mapstructure:"metrics"`
	Health           HealthConfig           `mapstructure:"health"`
	RateLimiter      RateLimiterConfig      `mapstructure:"rate_limiter"`
	Shutdown         ShutdownConfig         `mapstructure:"shutdown"`
	AIRescue         AIRescueConfig         `mapstructure:"ai_rescue"`
}

type MessagingConfig struct {
	RabbitMQ RabbitMQConfig `mapstructure:"rabbitmq"`
}

type RabbitMQConfig struct {
	URL           string            `mapstructure:"url"`
	Queues        QueuesConfig      `mapstructure:"queues"`
	Exchanges     ExchangeConfig    `mapstructure:"exchanges"`
	PrefetchCount int               `mapstructure:"prefetch_count"`
	DLQ           DLQConfig         `mapstructure:"dlq"`
	Resubscribe   ResubscribeConfig `mapstructure:"resubscribe"`
}

// DLQConfig configures the worker's dead-letter queue. The queue is only transport: there
// are no retry knobs, the flows retry on the engine (ADR 0051).
type DLQConfig struct {
	Enabled       bool   `mapstructure:"enabled"`
	DLXExchange   string `mapstructure:"dlx_exchange"`
	DLXRoutingKey string `mapstructure:"dlx_routing_key"`
}

// ToShared converts the local configuration into the shared rabbit.DLQConfig. MaxRetries
// is always 0: the transport never retries, whatever the configuration says.
func (c DLQConfig) ToShared() rabbit.DLQConfig {
	return rabbit.DLQConfig{
		Enabled:       c.Enabled,
		MaxRetries:    0,
		DLXExchange:   c.DLXExchange,
		DLXRoutingKey: c.DLXRoutingKey,
	}
}

type QueuesConfig struct {
	// MaterialUploaded es la cola del carril de materiales. Plan 040: el worker
	// dejó de consumirla (su processor/binding se retiraron); el plan 041 la revive
	// con su propio processor. Se conserva en config para ese retorno.
	MaterialUploaded string `mapstructure:"material_uploaded"`
	// AttemptReviewRequested es la cola del carril de revisión asistida (plan 040):
	// recibe los eventos attempt.review_requested que publica learning al hacer submit.
	AttemptReviewRequested string `mapstructure:"attempt_review_requested"`
	// QuestionPrepRequested es la cola del carril de preparación (plan 042 F2a):
	// recibe los eventos question.prep_requested que publica learning al crear/editar
	// una pregunta short_answer/open_ended. Canal propio por riel (D-042.3): NO comparte
	// cola con el carril de revisión.
	QuestionPrepRequested string `mapstructure:"question_prep_requested"`
	// MaterialAssessmentRequested es la cola del carril material→evaluación (plan 043 F3c):
	// recibe los eventos material.assessment_requested que publica learning al pedir la
	// generación de una evaluación desde un material. Canal propio por riel (D-043): NO
	// comparte cola con revisión ni preparación.
	MaterialAssessmentRequested string `mapstructure:"material_assessment_requested"`
}

type ExchangeConfig struct {
	// Materials lo publica learning (carril materiales). El worker sigue declarándolo
	// aunque no consuma su cola: el publisher no declara exchanges, así que un Rabbit
	// fresco rompería el publish de material si el worker dejara de declararlo.
	Materials string `mapstructure:"materials"`
	// Assessments lo publica learning para el carril de evaluaciones/revisión (plan 040).
	Assessments string `mapstructure:"assessments"`
}

type LoggingConfig struct {
	Level   string `mapstructure:"level"`
	Format  string `mapstructure:"format"`
	Env     string `mapstructure:"env"`
	Version string `mapstructure:"version"`
}

type MetricsConfig struct {
	Enabled bool `mapstructure:"enabled"`
	Port    int  `mapstructure:"port"`
}

type HealthConfig struct {
	Timeouts HealthTimeoutsConfig `mapstructure:"timeouts"`
}

type HealthTimeoutsConfig struct {
	RabbitMQ time.Duration `mapstructure:"rabbitmq"`
}

// APIIdentityConfig configuración para conexión con api-identity (autenticación centralizada)
type APIIdentityConfig struct {
	BaseURL      string        `mapstructure:"base_url"`
	Timeout      time.Duration `mapstructure:"timeout"`
	CacheTTL     time.Duration `mapstructure:"cache_ttl"`
	CacheEnabled bool          `mapstructure:"cache_enabled"`
	MaxBulkSize  int           `mapstructure:"max_bulk_size"`
}

// APIAcademicConfig configura el cliente M2M hacia edugo-api-academic (lectura de
// settings de escuela, plan 039 D-039.6). CacheTTL corto mitiga el riesgo de leer
// config por M2M en runtime (design 039 §7).
type APIAcademicConfig struct {
	BaseURL  string        `mapstructure:"base_url"`
	Timeout  time.Duration `mapstructure:"timeout"`
	CacheTTL time.Duration `mapstructure:"cache_ttl"`
}

// APILearningConfig configura el cliente M2M hacia edugo-api-learning. En 039 es
// solo andamiaje (stub); el plan 040 define qué endpoints consume.
type APILearningConfig struct {
	BaseURL string        `mapstructure:"base_url"`
	Timeout time.Duration `mapstructure:"timeout"`
}

// ServiceJWTConfig configura la firma del service JWT M2M (HS256) que el worker
// presenta a las APIs de dominio. Secret = SERVICE_JWT_SECRET (env, Secret
// Manager en cloud), distinto del secret de usuarios. Issuer/Audience siguen la
// convención del ecosistema (academic espera iss=edugo-identity, aud=edugo-api-academic).
type ServiceJWTConfig struct {
	Secret   string        `mapstructure:"secret"`
	Issuer   string        `mapstructure:"issuer"`
	Audience string        `mapstructure:"audience"`
	ClientID string        `mapstructure:"client_id"`
	TTL      time.Duration `mapstructure:"ttl"`
}

// LLMConfig agrupa la configuración de los providers LLM (plan 039 D-039.3, AR-WORKER.5).
// Las credenciales/URLs son de EduGo (NO por escuela); la política por escuela se lee
// vía M2M. Estos valores se inyectan al constructor del provider —el provider NUNCA
// lee env directo—.
type LLMConfig struct {
	Temperature float64                  `mapstructure:"temperature"`
	Hosts       map[string]LLMHostConfig `mapstructure:"hosts"`
	API         LLMAPIConfig             `mapstructure:"api"`
}

// LLMAPIConfig configura el provider por API (Claude). Env:
// LLM_API_PROVIDER, LLM_API_KEY (Secret Manager en cloud), LLM_API_MODEL.
type LLMAPIConfig struct {
	Provider  string        `mapstructure:"provider"`
	APIKey    string        `mapstructure:"api_key"`
	Model     string        `mapstructure:"model"`
	BaseURL   string        `mapstructure:"base_url"`
	Timeout   time.Duration `mapstructure:"timeout"`
	MaxTokens int           `mapstructure:"max_tokens"`
	// MaxInFlight caps the requests in flight against the paid provider (HU-IA.10).
	// Zero is the default (4). Env: LLM_API_MAX_IN_FLIGHT.
	MaxInFlight int `mapstructure:"max_in_flight"`
}

func (c *Config) Validate() error {
	if c.Messaging.RabbitMQ.URL == "" {
		return fmt.Errorf("RABBITMQ_URL is required")
	}
	if err := c.LLM.Validate(); err != nil {
		return err
	}
	if _, err := c.Messaging.RabbitMQ.Resubscribe.Settings(); err != nil {
		return err
	}
	if _, err := c.MaterialPipeline.Resolve(); err != nil {
		return err
	}
	_, err := c.AIRescue.Settings()
	return err
}

// GetAPIIdentityConfigWithDefaults retorna la configuración de api-identity con valores por defecto
func (c *Config) GetAPIIdentityConfigWithDefaults() APIIdentityConfig {
	cfg := c.APIIdentity
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://localhost:8070/api"
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.CacheTTL == 0 {
		cfg.CacheTTL = 60 * time.Second
	}
	if cfg.MaxBulkSize == 0 {
		cfg.MaxBulkSize = 50
	}
	return cfg
}

// GetAPIAcademicConfigWithDefaults retorna la config del cliente M2M de academic
// con defaults (base_url local :8060, timeout 5s, cache 60s).
func (c *Config) GetAPIAcademicConfigWithDefaults() APIAcademicConfig {
	cfg := c.APIAcademic
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://localhost:8060"
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.CacheTTL == 0 {
		cfg.CacheTTL = 60 * time.Second
	}
	return cfg
}

// GetAPILearningConfigWithDefaults retorna la config del stub M2M de learning con
// defaults (base_url local :8065, timeout 5s).
func (c *Config) GetAPILearningConfigWithDefaults() APILearningConfig {
	cfg := c.APILearning
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://localhost:8065"
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	return cfg
}

// GetServiceJWTConfigWithDefaults retorna la config del service JWT con defaults.
// Issuer/Audience/ClientID por convención del ecosistema; Secret NO tiene default
// (viene de env SERVICE_JWT_SECRET, vacío en local sin M2M real).
func (c *Config) GetServiceJWTConfigWithDefaults() ServiceJWTConfig {
	cfg := c.ServiceJWT
	if cfg.Issuer == "" {
		cfg.Issuer = "edugo-identity"
	}
	if cfg.Audience == "" {
		cfg.Audience = "edugo-api-academic"
	}
	if cfg.ClientID == "" {
		cfg.ClientID = "edugo-worker"
	}
	if cfg.TTL == 0 {
		cfg.TTL = 15 * time.Minute
	}
	return cfg
}

// GetLLMConfigWithDefaults retorna la config LLM con defaults conservadores.
func (c *Config) GetLLMConfigWithDefaults() LLMConfig {
	cfg := c.LLM
	if cfg.API.Provider == "" {
		cfg.API.Provider = "anthropic"
	}
	if cfg.API.Timeout == 0 {
		cfg.API.Timeout = 60 * time.Second
	}
	if cfg.API.MaxTokens == 0 {
		cfg.API.MaxTokens = 4096
	}
	cfg.Hosts = cfg.resolvedHosts()
	return cfg
}

// GetMetricsConfigWithDefaults retorna la configuración de métricas con valores por defecto
func (c *Config) GetMetricsConfigWithDefaults() MetricsConfig {
	cfg := c.Metrics
	if cfg.Port == 0 {
		cfg.Port = 9090
	}
	return cfg
}

// GetHealthConfigWithDefaults retorna la configuración de health checks con valores por defecto
func (c *Config) GetHealthConfigWithDefaults() HealthConfig {
	cfg := c.Health
	if cfg.Timeouts.RabbitMQ == 0 {
		cfg.Timeouts.RabbitMQ = 3 * time.Second
	}
	return cfg
}

// GetDeadLetterConfigWithDefaults returns the dead-letter configuration with its defaults.
func (c *Config) GetDeadLetterConfigWithDefaults() DLQConfig {
	cfg := c.Messaging.RabbitMQ.DLQ

	if !cfg.Enabled {
		cfg.Enabled = true
	}
	if cfg.DLXExchange == "" {
		cfg.DLXExchange = "edugo_dlx"
	}
	if cfg.DLXRoutingKey == "" {
		// El único consumidor activo del worker es el carril de revisión (plan 040);
		// la cola muerta se nombra por él. Es también el nombre de la cola DLQ que
		// declara el consumer compartido (setupDLQ usa la routing key como nombre).
		cfg.DLXRoutingKey = "edugo.attempt.review_requested.dlq"
	}

	return cfg
}

// GetExchangesConfigWithDefaults retorna la configuración de exchanges con valores por defecto
func (c *Config) GetExchangesConfigWithDefaults() ExchangeConfig {
	cfg := c.Messaging.RabbitMQ.Exchanges
	if cfg.Materials == "" {
		cfg.Materials = "edugo.materials"
	}
	if cfg.Assessments == "" {
		cfg.Assessments = "edugo.assessments"
	}
	return cfg
}

// GetQueuesConfigWithDefaults retorna la configuración de colas con valores por defecto.
func (c *Config) GetQueuesConfigWithDefaults() QueuesConfig {
	cfg := c.Messaging.RabbitMQ.Queues
	if cfg.MaterialUploaded == "" {
		cfg.MaterialUploaded = "edugo.material.uploaded"
	}
	if cfg.AttemptReviewRequested == "" {
		cfg.AttemptReviewRequested = "edugo.attempt.review_requested"
	}
	if cfg.QuestionPrepRequested == "" {
		cfg.QuestionPrepRequested = "edugo.question.prep_requested"
	}
	if cfg.MaterialAssessmentRequested == "" {
		cfg.MaterialAssessmentRequested = "edugo.material.assessment.requested"
	}
	return cfg
}

// PrepDLQName es el nombre de la cola muerta del carril de preparación. Sigue la
// convención del carril de revisión (cola + ".dlq"): dead-letters propios por riel.
func (c QueuesConfig) PrepDLQName() string {
	q := c.QuestionPrepRequested
	if q == "" {
		q = "edugo.question.prep_requested"
	}
	return q + ".dlq"
}

// MaterialAssessmentDLQName es el nombre de la cola muerta del carril material→
// evaluación (plan 043 F3c). Sigue la convención de los otros rieles (cola + ".dlq"):
// dead-letters propios por riel.
func (c QueuesConfig) MaterialAssessmentDLQName() string {
	q := c.MaterialAssessmentRequested
	if q == "" {
		q = "edugo.material.assessment.requested"
	}
	return q + ".dlq"
}

// RateLimiterConfig configuración del rate limiter
type RateLimiterConfig struct {
	Enabled     bool                            `mapstructure:"enabled"`
	ByEventType map[string]EventRateLimitConfig `mapstructure:"by_event_type"`
	Default     EventRateLimitConfig            `mapstructure:"default"`
}

// EventRateLimitConfig configuración de rate limiting para un tipo de evento
type EventRateLimitConfig struct {
	RequestsPerSecond float64 `mapstructure:"requests_per_second"`
	BurstSize         float64 `mapstructure:"burst_size"`
}

// GetRateLimiterConfigWithDefaults retorna la configuración del rate limiter con valores por defecto
func (c *Config) GetRateLimiterConfigWithDefaults() RateLimiterConfig {
	cfg := c.RateLimiter

	// Si no hay configuración por defecto, establecer una razonable
	if cfg.Default.RequestsPerSecond == 0 {
		cfg.Default.RequestsPerSecond = 10
	}
	if cfg.Default.BurstSize == 0 {
		cfg.Default.BurstSize = 20
	}

	return cfg
}

// ShutdownConfig configuración del graceful shutdown
type ShutdownConfig struct {
	Timeout         time.Duration `mapstructure:"timeout"`
	WaitForMessages bool          `mapstructure:"wait_for_messages"`
}

// GetShutdownConfigWithDefaults retorna la configuración de shutdown con valores por defecto
func (c *Config) GetShutdownConfigWithDefaults() ShutdownConfig {
	cfg := c.Shutdown

	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Second
	}

	// WaitForMessages viene directamente de la configuración sin defaults
	// El valor en config.yaml define el comportamiento

	return cfg
}
