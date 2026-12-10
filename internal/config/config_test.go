package config

import (
	"testing"
	"time"

	rabbit "github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	"github.com/stretchr/testify/assert"
)

func TestGetRateLimiterConfigWithDefaults_ConValoresConfigurados(t *testing.T) {
	// Configuración con valores específicos
	cfg := &Config{
		RateLimiter: RateLimiterConfig{
			Enabled: true,
			Default: EventRateLimitConfig{
				RequestsPerSecond: 50.0,
				BurstSize:         100.0,
			},
			ByEventType: map[string]EventRateLimitConfig{
				"material_uploaded": {
					RequestsPerSecond: 30.0,
					BurstSize:         60.0,
				},
				"assessment_attempt": {
					RequestsPerSecond: 40.0,
					BurstSize:         80.0,
				},
			},
		},
	}

	result := cfg.GetRateLimiterConfigWithDefaults()

	assert.True(t, result.Enabled, "El rate limiter debería estar habilitado")
	assert.Equal(t, 50.0, result.Default.RequestsPerSecond, "Requests por segundo por defecto deberían ser 50")
	assert.Equal(t, 100.0, result.Default.BurstSize, "Burst size por defecto debería ser 100")

	// Verificar configuraciones específicas por tipo de evento
	materialConfig, exists := result.ByEventType["material_uploaded"]
	assert.True(t, exists, "Debería existir configuración para material_uploaded")
	assert.Equal(t, 30.0, materialConfig.RequestsPerSecond)
	assert.Equal(t, 60.0, materialConfig.BurstSize)

	assessmentConfig, exists := result.ByEventType["assessment_attempt"]
	assert.True(t, exists, "Debería existir configuración para assessment_attempt")
	assert.Equal(t, 40.0, assessmentConfig.RequestsPerSecond)
	assert.Equal(t, 80.0, assessmentConfig.BurstSize)
}

func TestGetRateLimiterConfigWithDefaults_SinConfiguracion(t *testing.T) {
	// Sin configuración explícita (valores en cero)
	cfg := &Config{
		RateLimiter: RateLimiterConfig{
			Enabled: false,
		},
	}

	result := cfg.GetRateLimiterConfigWithDefaults()

	// Verificar valores por defecto establecidos en el código
	assert.False(t, result.Enabled, "El rate limiter debería estar deshabilitado por defecto")
	assert.Equal(t, 10.0, result.Default.RequestsPerSecond, "Requests por segundo por defecto deberían ser 10")
	assert.Equal(t, 20.0, result.Default.BurstSize, "Burst size por defecto debería ser 20")
	assert.Nil(t, result.ByEventType, "No debería haber configuraciones por tipo de evento")
}

func TestGetRateLimiterConfigWithDefaults_ConfiguracionParcial(t *testing.T) {
	// Solo requests per second configurado, burst size en cero
	cfg := &Config{
		RateLimiter: RateLimiterConfig{
			Enabled: true,
			Default: EventRateLimitConfig{
				RequestsPerSecond: 25.0,
				BurstSize:         0, // No configurado
			},
		},
	}

	result := cfg.GetRateLimiterConfigWithDefaults()

	assert.True(t, result.Enabled)
	assert.Equal(t, 25.0, result.Default.RequestsPerSecond, "Debería respetar el valor configurado")
	assert.Equal(t, 20.0, result.Default.BurstSize, "Debería aplicar el valor por defecto para BurstSize")
}

func TestGetRateLimiterConfigWithDefaults_MultipleEventTypes(t *testing.T) {
	// Múltiples tipos de eventos con diferentes configuraciones
	cfg := &Config{
		RateLimiter: RateLimiterConfig{
			Enabled: true,
			Default: EventRateLimitConfig{
				RequestsPerSecond: 15.0,
				BurstSize:         30.0,
			},
			ByEventType: map[string]EventRateLimitConfig{
				"event_type_1": {
					RequestsPerSecond: 5.0,
					BurstSize:         10.0,
				},
				"event_type_2": {
					RequestsPerSecond: 20.0,
					BurstSize:         40.0,
				},
				"event_type_3": {
					RequestsPerSecond: 100.0,
					BurstSize:         200.0,
				},
			},
		},
	}

	result := cfg.GetRateLimiterConfigWithDefaults()

	assert.Len(t, result.ByEventType, 3, "Deberían existir 3 tipos de eventos configurados")

	// Verificar cada tipo de evento
	for eventType, expectedConfig := range cfg.RateLimiter.ByEventType {
		actualConfig, exists := result.ByEventType[eventType]
		assert.True(t, exists, "Debería existir configuración para %s", eventType)
		assert.Equal(t, expectedConfig.RequestsPerSecond, actualConfig.RequestsPerSecond)
		assert.Equal(t, expectedConfig.BurstSize, actualConfig.BurstSize)
	}
}

func TestEventRateLimitConfig_ValoresZero(t *testing.T) {
	// Validar comportamiento cuando ambos valores son cero
	cfg := &Config{
		RateLimiter: RateLimiterConfig{
			Default: EventRateLimitConfig{
				RequestsPerSecond: 0,
				BurstSize:         0,
			},
		},
	}

	result := cfg.GetRateLimiterConfigWithDefaults()

	// Ambos deberían tomar valores por defecto
	assert.Equal(t, 10.0, result.Default.RequestsPerSecond)
	assert.Equal(t, 20.0, result.Default.BurstSize)
}

func TestGetAPIIdentityConfigWithDefaults_ConValoresConfigurados(t *testing.T) {
	cfg := &Config{
		APIIdentity: APIIdentityConfig{
			BaseURL:      "http://api-identity:8070/api",
			Timeout:      10 * time.Second,
			CacheTTL:     120 * time.Second,
			CacheEnabled: true,
			MaxBulkSize:  100,
		},
	}

	result := cfg.GetAPIIdentityConfigWithDefaults()

	assert.Equal(t, "http://api-identity:8070/api", result.BaseURL)
	assert.Equal(t, 10*time.Second, result.Timeout)
	assert.Equal(t, 120*time.Second, result.CacheTTL)
	assert.True(t, result.CacheEnabled)
	assert.Equal(t, 100, result.MaxBulkSize)
}

func TestGetAPIIdentityConfigWithDefaults_SinConfiguracion(t *testing.T) {
	cfg := &Config{}

	result := cfg.GetAPIIdentityConfigWithDefaults()

	assert.Equal(t, "http://localhost:8070/api", result.BaseURL, "Debería usar BaseURL por defecto")
	assert.Equal(t, 5*time.Second, result.Timeout, "Debería usar timeout por defecto")
	assert.Equal(t, 60*time.Second, result.CacheTTL, "Debería usar CacheTTL por defecto")
	assert.Equal(t, 50, result.MaxBulkSize, "Debería usar MaxBulkSize por defecto")
}

func TestGetMetricsConfigWithDefaults_ConValoresConfigurados(t *testing.T) {
	cfg := &Config{
		Metrics: MetricsConfig{
			Enabled: true,
			Port:    8080,
		},
	}

	result := cfg.GetMetricsConfigWithDefaults()

	assert.True(t, result.Enabled)
	assert.Equal(t, 8080, result.Port)
}

func TestGetMetricsConfigWithDefaults_SinConfiguracion(t *testing.T) {
	cfg := &Config{}

	result := cfg.GetMetricsConfigWithDefaults()

	assert.Equal(t, 9090, result.Port, "Debería usar puerto 9090 por defecto")
}

func TestGetHealthConfigWithDefaults_ConValoresConfigurados(t *testing.T) {
	cfg := &Config{
		Health: HealthConfig{
			Timeouts: HealthTimeoutsConfig{
				RabbitMQ: 6 * time.Second,
			},
		},
	}

	result := cfg.GetHealthConfigWithDefaults()

	assert.Equal(t, 6*time.Second, result.Timeouts.RabbitMQ)
}

func TestGetHealthConfigWithDefaults_SinConfiguracion(t *testing.T) {
	cfg := &Config{}

	result := cfg.GetHealthConfigWithDefaults()

	assert.Equal(t, 3*time.Second, result.Timeouts.RabbitMQ, "RabbitMQ timeout por defecto debería ser 3s")
}

func TestValidate_ConfiguracionCompleta(t *testing.T) {
	cfg := &Config{
		Messaging: MessagingConfig{
			RabbitMQ: RabbitMQConfig{
				URL: "amqp://localhost:5672",
			},
		},
	}

	err := cfg.Validate()
	assert.NoError(t, err, "La validación debería pasar con configuración completa")
}

func TestValidate_SinRabbitMQURL(t *testing.T) {
	cfg := &Config{}

	err := cfg.Validate()
	assert.Error(t, err, "Debería fallar sin RABBITMQ_URL")
	assert.Contains(t, err.Error(), "RABBITMQ_URL is required")
}

// TestDLQConfig_NoRetries: the queue is only transport. Whatever the dead-letter
// configuration says, the shared consumer gets zero retries and no backoff.
func TestDLQConfig_NoRetries(t *testing.T) {
	cases := map[string]DLQConfig{
		"zero value": {},
		"defaults":   (&Config{}).GetDeadLetterConfigWithDefaults(),
		"custom":     {Enabled: true, DLXExchange: "custom_dlx", DLXRoutingKey: "custom.dlq"},
	}
	for name, cfg := range cases {
		got := cfg.ToShared()
		if got.MaxRetries != 0 {
			t.Errorf("%s: ToShared().MaxRetries = %d, want 0", name, got.MaxRetries)
		}
		// Whole-struct equality: no delay, no backoff and nothing else set either.
		want := rabbit.DLQConfig{Enabled: cfg.Enabled, DLXExchange: cfg.DLXExchange, DLXRoutingKey: cfg.DLXRoutingKey}
		if got != want {
			t.Errorf("%s: ToShared() = %+v, want %+v", name, got, want)
		}
	}
}

// TestDeadLetterConfigWithDefaults: an empty configuration enables the dead-letter queue
// and names it after the review lane; explicit names survive.
func TestDeadLetterConfigWithDefaults(t *testing.T) {
	got := (&Config{}).GetDeadLetterConfigWithDefaults()
	want := DLQConfig{Enabled: true, DLXExchange: "edugo_dlx", DLXRoutingKey: "edugo.attempt.review_requested.dlq"}
	if got != want {
		t.Errorf("defaults = %+v, want %+v", got, want)
	}
	cfg := &Config{}
	cfg.Messaging.RabbitMQ.DLQ = DLQConfig{DLXExchange: "x_dlx", DLXRoutingKey: "x.dlq"}
	got = cfg.GetDeadLetterConfigWithDefaults()
	if !got.Enabled || got.DLXExchange != "x_dlx" || got.DLXRoutingKey != "x.dlq" {
		t.Errorf("explicit names must survive: %+v", got)
	}
}
