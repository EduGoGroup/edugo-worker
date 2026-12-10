package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Rate limiter metrics.
var (
	// RateLimiterWaits cuenta las veces que se esperó por rate limiter
	RateLimiterWaits = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "worker_rate_limiter_waits_total",
			Help: "Total number of times rate limiter caused waiting by event type",
		},
		[]string{"event_type"},
	)

	// RateLimiterWaitDuration mide el tiempo de espera por rate limiter
	RateLimiterWaitDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "worker_rate_limiter_wait_duration_seconds",
			Help:    "Duration of rate limiter waits in seconds by event type",
			Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1},
		},
		[]string{"event_type"},
	)

	// RateLimiterTokens indica tokens disponibles por tipo de evento
	RateLimiterTokens = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "worker_rate_limiter_tokens_available",
			Help: "Number of tokens currently available by event type",
		},
		[]string{"event_type"},
	)

	// RateLimiterAllowed cuenta requests permitidos por tipo de evento
	RateLimiterAllowed = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "worker_rate_limiter_allowed_total",
			Help: "Total number of requests allowed by rate limiter by event type",
		},
		[]string{"event_type"},
	)
)

// RecordRateLimiterWait registra una espera causada por rate limiter
func RecordRateLimiterWait(eventType string, durationSeconds float64) {
	RateLimiterWaits.WithLabelValues(eventType).Inc()
	RateLimiterWaitDuration.WithLabelValues(eventType).Observe(durationSeconds)
}

// RecordRateLimiterAllowed registra un request permitido por rate limiter
func RecordRateLimiterAllowed(eventType string) {
	RateLimiterAllowed.WithLabelValues(eventType).Inc()
}

// UpdateRateLimiterTokens actualiza la métrica de tokens disponibles
func UpdateRateLimiterTokens(eventType string, tokens float64) {
	RateLimiterTokens.WithLabelValues(eventType).Set(tokens)
}

// InferenceWaitSeconds measures how long a call or a message waited for its inference
// turn, by limiter ("local", "api") (HU-IA.10).
var InferenceWaitSeconds = promauto.NewHistogramVec(
	prometheus.HistogramOpts{
		Name:    "worker_inference_wait_seconds",
		Help:    "Time waited for an inference turn in seconds by limiter",
		Buckets: []float64{0.01, 0.1, 1, 5, 15, 30, 60, 120, 300, 600, 1800},
	},
	[]string{"limiter"},
)

// RecordInferenceWait records one wait for an inference turn.
func RecordInferenceWait(limiter string, waitSeconds float64) {
	InferenceWaitSeconds.WithLabelValues(limiter).Observe(waitSeconds)
}

// LocalInferencePaused indicates whether local Ollama inference is currently paused
// because the readiness gate is closed (1=paused, 0=open) for a given host (AR-MINT.4).
var LocalInferencePaused = promauto.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "worker_local_inference_paused",
		Help: "Whether local Ollama inference is currently paused (1=paused, 0=open)",
	},
	[]string{"host"},
)

// LaneSubscribed indicates whether a worker lane is currently subscribed to RabbitMQ
// (1=subscribed, 0=disconnected) (AR-MINT.4).
var LaneSubscribed = promauto.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "worker_lane_subscribed",
		Help: "Whether a worker lane is currently subscribed to RabbitMQ (1=subscribed, 0=disconnected)",
	},
	[]string{"lane"},
)

// SetLocalInferencePaused updates the local inference paused gauge for the given host.
func SetLocalInferencePaused(host string, paused bool) {
	if paused {
		LocalInferencePaused.WithLabelValues(host).Set(1)
		return
	}
	LocalInferencePaused.WithLabelValues(host).Set(0)
}

// SetLaneSubscribed updates the subscription status gauge for the given lane.
func SetLaneSubscribed(lane string, subscribed bool) {
	if subscribed {
		LaneSubscribed.WithLabelValues(lane).Set(1)
		return
	}
	LaneSubscribed.WithLabelValues(lane).Set(0)
}
