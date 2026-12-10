package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	rabbit "github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/application/rescue"
	"github.com/EduGoGroup/edugo-worker/internal/bootstrap"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/messaging/lane"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/metrics"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/ratelimiter"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/shutdown"
	amqp "github.com/rabbitmq/amqp091-go"
)

func main() {
	log.Println("🔄 EduGo Worker iniciando...")

	ctx := context.Background()

	// 1. Cargar configuración y política de inferencia
	cfg, err := config.Load()
	if err != nil {
		log.Fatal("❌ Error cargando configuración:", err)
	}
	pol, polSrc, err := bootstrap.LoadPolicy(cfg, config.Environment(), nil)
	if err != nil {
		log.Fatal("❌ Error cargando política de inferencia: ", err)
	}

	// 2. Inicializar infraestructura usando ResourceBuilder
	resources, cleanup, err := bootstrap.NewResourceBuilder(ctx, cfg).
		WithLogger().
		WithPolicy(pol, polSrc).
		WithSharedMetrics().
		WithRabbitMQ().
		WithAuthClient().
		WithM2MClients().
		WithExecutors().
		WithLLMProvider().
		WithInfrastructure().
		WithProcessors().
		WithHealthChecks().
		WithMetricsServer().
		Build()

	if err != nil {
		log.Fatal("❌ Error inicializando infraestructura:", err)
	}
	// Nota: No usamos defer cleanup() aquí porque lo gestionamos
	// a través del graceful shutdown usando patrón LIFO (Last In, First Out)
	// para cerrar recursos en orden inverso a su inicialización

	resources.Logger.Info("✅ Worker iniciado correctamente")

	// 3. Configurar RabbitMQ queue y exchange
	if err := setupRabbitMQ(resources.RabbitMQChannel, cfg); err != nil {
		resources.Logger.Error("Error configurando RabbitMQ", "error", err.Error())
		log.Fatal(err)
	}

	// 4. Configurar rate limiter
	var rateLimiter *ratelimiter.MultiRateLimiter
	rateLimiterCfg := cfg.GetRateLimiterConfigWithDefaults()

	if rateLimiterCfg.Enabled {
		// Convertir configuración a formato esperado por MultiRateLimiter
		configs := make(map[string]ratelimiter.Config)
		for eventType, eventCfg := range rateLimiterCfg.ByEventType {
			configs[eventType] = ratelimiter.Config{
				RequestsPerSecond: eventCfg.RequestsPerSecond,
				BurstSize:         eventCfg.BurstSize,
			}
		}

		// Configuración por defecto
		defaultCfg := &ratelimiter.Config{
			RequestsPerSecond: rateLimiterCfg.Default.RequestsPerSecond,
			BurstSize:         rateLimiterCfg.Default.BurstSize,
		}

		rateLimiter = ratelimiter.NewMulti(configs, defaultCfg)
		resources.Logger.Info("✅ Rate limiter habilitado",
			"configured_events", len(configs),
			"default_rps", defaultCfg.RequestsPerSecond,
			"default_burst", defaultCfg.BurstSize)
	} else {
		resources.Logger.Info("⚠️  Rate limiter deshabilitado")
	}

	// 5. Configurar opciones DLQ comunes para los carriles
	prefetchCount := cfg.Messaging.RabbitMQ.PrefetchCount
	if prefetchCount == 0 {
		prefetchCount = 5
	}

	dlqCfg := cfg.GetDLQConfigWithDefaults().ToShared()
	resubscribeCfg, err := cfg.Messaging.RabbitMQ.Resubscribe.Settings()
	if err != nil {
		log.Fatal("❌ Configuración rabbitmq.resubscribe inválida:", err)
	}

	// 6. Crear handler con rate limiting integrado. El registry va envuelto en el aviso
	// del fallo (HU-IA.6): cuando un mensaje de revisión o de preparación va a morir, el
	// worker lo avisa a learning sin cambiar el error que ve el consumer.
	messages := processor.NewFailureReportingProcessor(resources.ProcessorRegistry, resources.LearningRescueClient, resources.Logger)
	handler := func(ctx context.Context, body []byte) error {
		if rateLimiter != nil {
			eventType := "unknown"
			var base struct {
				EventType string `json:"event_type"`
			}
			if err := json.Unmarshal(body, &base); err == nil && base.EventType != "" {
				eventType = base.EventType
			}

			start := time.Now()
			if err := rateLimiter.Wait(ctx, eventType); err != nil {
				return fmt.Errorf("rate limiter interrupted: %w", err)
			}
			waitDuration := time.Since(start).Seconds()
			metrics.RecordRateLimiterWait(eventType, waitDuration)
			metrics.RecordRateLimiterAllowed(eventType)
			if tokens := rateLimiter.Tokens(eventType); tokens >= 0 {
				metrics.UpdateRateLimiterTokens(eventType, tokens)
			}
		}

		resources.Logger.Info("Mensaje recibido", "size", len(body))
		if err := messages.Process(ctx, body); err != nil {
			resources.Logger.Error("Error procesando evento", "error", err.Error())
			return err
		}
		resources.Logger.Info("Evento procesado exitosamente")
		return nil
	}

	// 7. Iniciar supervisores por carril (conexión + consumidor propio por carril; AR-MINT.4)
	queuesCfg := cfg.GetQueuesConfigWithDefaults()
	reviewQueue := queuesCfg.AttemptReviewRequested
	prepQueue := queuesCfg.QuestionPrepRequested
	materialQueue := queuesCfg.MaterialAssessmentRequested

	specs := defaultLaneSpecs(queuesCfg, dlqCfg)
	supervisors := make([]*lane.Supervisor, 0, len(specs))
	for _, s := range specs {
		consumerCfg := buildLaneConsumerConfig(s, prefetchCount, dlqCfg, resources.Logger)
		sup := lane.NewSupervisor(lane.SupervisorConfig{
			Lane:          s.name,
			Queue:         s.queue,
			Handler:       handler,
			Factory:       lane.NewRabbitFactory(cfg.Messaging.RabbitMQ.URL, consumerCfg),
			InitialDelay:  resubscribeCfg.InitialDelay,
			MaxDelay:      resubscribeCfg.MaxDelay,
			Logger:        resources.Logger,
			OnStateChange: metrics.SetLaneSubscribed,
		})
		if err := sup.Start(ctx); err != nil {
			for _, started := range supervisors {
				_ = started.Shutdown(ctx, false)
			}
			resources.Logger.Error("Error iniciando supervisor de carril", "lane", s.name, "error", err.Error())
			log.Fatal(err)
		}
		supervisors = append(supervisors, sup)
	}

	resources.Logger.Info("Worker escuchando eventos",
		"review_queue", reviewQueue,
		"prep_queue", prepQueue,
		"material_queue", materialQueue,
		"prefetch_count", prefetchCount,
		"dlq_enabled", dlqCfg.Enabled,
		"max_retries", dlqCfg.MaxRetries)

	// 7b. Planificador del rescate (HU-IA.6): cada ai_rescue.sweep_interval pide el
	// barrido a learning. Con ai_rescue.enabled=false no arranca; con la puerta local
	// cerrada omite el tic (AR-MINT.4, Decisión 1).
	rescueSettings, err := cfg.AIRescue.Settings()
	if err != nil {
		log.Fatal("❌ Configuración ai_rescue inválida:", err)
	}
	sweeperCtx, cancelSweeper := context.WithCancel(ctx)
	sweeperDone, sweeperStarted := rescue.NewSweeper(resources.LearningRescueClient, rescueSettings, resources.Logger).
		WithSkip(resources.AnyAssignedHostPaused).
		Start(sweeperCtx)

	// 8. Configurar graceful shutdown
	shutdownCfg := cfg.GetShutdownConfigWithDefaults()
	gracefulShutdown := shutdown.NewGracefulShutdown(shutdownCfg.Timeout, resources.Logger)

	// 9. Registrar tareas de shutdown en orden inverso de inicialización
	// Ultimo en inicializarse, primero en cerrarse (LIFO)

	// 9.1 Detener supervisores de carriles (cierra conexión antes de cancelar contexto; Decisión 12)
	gracefulShutdown.Register("consumer", func(shutdownCtx context.Context) error {
		resources.Logger.Info("Deteniendo supervisores de carriles...")
		var wg sync.WaitGroup
		errs := make(chan error, len(supervisors))
		for _, sup := range supervisors {
			wg.Add(1)
			go func(s *lane.Supervisor) {
				defer wg.Done()
				if err := s.Shutdown(shutdownCtx, shutdownCfg.WaitForMessages); err != nil {
					resources.Logger.Warn("Supervisor detenido con error", "error", err.Error())
					errs <- err
				}
			}(sup)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			return err
		}
		return nil
	})

	// 9.2 Cerrar servidor de metricas
	gracefulShutdown.Register("metrics_server", func(shutdownCtx context.Context) error {
		resources.Logger.Info("Cerrando servidor de métricas...")
		if resources.MetricsServer != nil {
			return resources.MetricsServer.Shutdown(shutdownCtx)
		}
		return nil
	})

	// 9.3 Ejecutar cleanup de recursos (RabbitMQ, logger, etc.)
	gracefulShutdown.Register("infrastructure_cleanup", func(shutdownCtx context.Context) error {
		resources.Logger.Info("Ejecutando cleanup de infraestructura...")
		return cleanup()
	})

	// 9.4 Detener el planificador del rescate. Se registra el último para que, en LIFO,
	// sea lo primero en pararse: ningún barrido nuevo durante el apagado.
	gracefulShutdown.Register("rescue_sweeper", func(shutdownCtx context.Context) error {
		cancelSweeper()
		if !sweeperStarted {
			return nil
		}
		select {
		case <-sweeperDone:
			return nil
		case <-shutdownCtx.Done():
			return fmt.Errorf("el planificador del rescate no se detuvo a tiempo: %w", shutdownCtx.Err())
		}
	})

	// 10. Esperar senal de shutdown y ejecutar
	resources.Logger.Info("Worker listo - esperando mensajes...")

	if err := gracefulShutdown.WaitForSignal(); err != nil {
		resources.Logger.Error("❌ Errores durante shutdown", "error", err.Error())
		log.Fatal(err)
	}

	resources.Logger.Info("✅ Worker cerrado correctamente")
}

type laneSpec struct {
	name         string
	queue        string
	consumerName string
	dlxKey       string
}

func defaultLaneSpecs(queuesCfg config.QueuesConfig, dlqCfg rabbit.DLQConfig) []laneSpec {
	return []laneSpec{
		{name: "review", queue: queuesCfg.AttemptReviewRequested, consumerName: "edugo-worker", dlxKey: dlqCfg.DLXRoutingKey},
		{name: "prep", queue: queuesCfg.QuestionPrepRequested, consumerName: "edugo-worker-prep", dlxKey: queuesCfg.PrepDLQName()},
		{name: "material", queue: queuesCfg.MaterialAssessmentRequested, consumerName: "edugo-worker-material", dlxKey: queuesCfg.MaterialAssessmentDLQName()},
	}
}

// buildLaneConsumerConfig builds the per-lane RabbitMQ consumer configuration.
// The three lanes (material, review and prep) delegate retries to the flow engine, so
// RabbitMQ never retries (MaxRetries=0) and dead-letters any handler error immediately
// via WithTransportHooks.
func buildLaneConsumerConfig(spec laneSpec, prefetchCount int, baseDLQ rabbit.DLQConfig, log logger.Logger) rabbit.ConsumerConfig {
	laneDLQ := baseDLQ
	laneDLQ.DLXRoutingKey = spec.dlxKey
	consumerCfg := rabbit.ConsumerConfig{
		Name:          spec.consumerName,
		AutoAck:       false,
		PrefetchCount: prefetchCount,
		DLQ:           laneDLQ,
	}
	if spec.name == "material" || spec.name == "review" || spec.name == "prep" {
		laneDLQ.MaxRetries = 0
		consumerCfg.DLQ = laneDLQ
		return bootstrap.WithTransportHooks(consumerCfg, log)
	}
	return bootstrap.WithFailureHooks(consumerCfg, log)
}

// setupRabbitMQ configures exchanges, queue and bindings.
//
// Post-diet topology (plan 040 §6.2):
//   - Declares the exchange `edugo.assessments` (topic, durable) — review lane.
//   - Declares the queue `edugo.attempt.review_requested` (durable, priority + DLX) and
//     binds it to `edugo.assessments` with routing key `attempt.review_requested`. It is
//     the queue the worker consumes today (the review flow, internal/flow/review).
//   - Still declares the exchange `edugo.materials` even though it does NOT consume its
//     queue: learning publishes there and the publisher does not declare exchanges; a
//     fresh Rabbit would break material publishing if the worker stopped declaring it.
//     Plan 041 revives the queue/consumer.
//   - Coherent DLX: the queue's `x-dead-letter-exchange` arg takes its name from config
//     (it used to hardcode `edugo_dlq`, which nobody declared, while the consumer declares
//     `edugo_dlx`). `x-dead-letter-routing-key` is added so the native dead-letter lands
//     in the same DLQ queue that the shared consumer declares.
func setupRabbitMQ(ch *amqp.Channel, cfg *config.Config) error {
	exchanges := cfg.GetExchangesConfigWithDefaults()
	queues := cfg.GetQueuesConfigWithDefaults()
	dlq := cfg.GetDLQConfigWithDefaults()

	// Declarar exchange de materiales (solo declaración; sin cola/consumer — plan 041).
	if err := ch.ExchangeDeclare(
		exchanges.Materials,
		"topic",
		true,  // durable
		false, // auto-deleted
		false, // internal
		false, // no-wait
		nil,
	); err != nil {
		return fmt.Errorf("error declarando materials exchange: %w", err)
	}

	// Declarar exchange de evaluaciones (carril de revisión).
	if err := ch.ExchangeDeclare(
		exchanges.Assessments,
		"topic",
		true,  // durable
		false, // auto-deleted
		false, // internal
		false, // no-wait
		nil,
	); err != nil {
		return fmt.Errorf("error declarando assessments exchange: %w", err)
	}

	// Declarar cola de revisión con prioridad + DLX coherente con config.
	_, err := ch.QueueDeclare(
		queues.AttemptReviewRequested,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		amqp.Table{
			"x-max-priority":            10,
			"x-dead-letter-exchange":    dlq.DLXExchange,
			"x-dead-letter-routing-key": dlq.DLXRoutingKey,
		},
	)
	if err != nil {
		return fmt.Errorf("error declarando cola de revisión: %w", err)
	}

	// Bind cola de revisión al routing key attempt.review_requested.
	if err := ch.QueueBind(
		queues.AttemptReviewRequested,
		"attempt.review_requested",
		exchanges.Assessments,
		false,
		nil,
	); err != nil {
		return fmt.Errorf("error binding cola de revisión: %w", err)
	}

	// Cola del carril de PREPARACIÓN (plan 042 F2a): canal propio por riel (D-042.3),
	// sobre el mismo exchange edugo.assessments pero con routing key y DLQ propias
	// (no comparte cola con revisión). Su dead-letter cae en la DLQ del riel de prep.
	if _, err := ch.QueueDeclare(
		queues.QuestionPrepRequested,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		amqp.Table{
			"x-max-priority":            10,
			"x-dead-letter-exchange":    dlq.DLXExchange,
			"x-dead-letter-routing-key": queues.PrepDLQName(),
		},
	); err != nil {
		return fmt.Errorf("error declarando cola de preparación: %w", err)
	}

	// Bind cola de preparación al routing key question.prep_requested.
	if err := ch.QueueBind(
		queues.QuestionPrepRequested,
		events.EventTypeQuestionPrepRequested,
		exchanges.Assessments,
		false,
		nil,
	); err != nil {
		return fmt.Errorf("error binding cola de preparación: %w", err)
	}

	// Cola del carril MATERIAL→EVALUACIÓN (plan 043 F3c): canal propio por riel. A
	// diferencia de revisión/preparación, se bindea al exchange edugo.materials (donde
	// learning publica material.assessment_requested), con routing key y DLQ propias.
	if _, err := ch.QueueDeclare(
		queues.MaterialAssessmentRequested,
		true,  // durable
		false, // delete when unused
		false, // exclusive
		false, // no-wait
		amqp.Table{
			"x-max-priority":            10,
			"x-dead-letter-exchange":    dlq.DLXExchange,
			"x-dead-letter-routing-key": queues.MaterialAssessmentDLQName(),
		},
	); err != nil {
		return fmt.Errorf("error declarando cola de materiales: %w", err)
	}

	// Bind cola de materiales al routing key material.assessment_requested sobre el
	// exchange edugo.materials.
	if err := ch.QueueBind(
		queues.MaterialAssessmentRequested,
		events.EventTypeMaterialAssessmentRequested,
		exchanges.Materials,
		false,
		nil,
	); err != nil {
		return fmt.Errorf("error binding cola de materiales: %w", err)
	}

	return nil
}
