package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	rabbit "github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/application/rescue"
	"github.com/EduGoGroup/edugo-worker/internal/bootstrap"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/messaging/lane"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/metrics"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/ratelimiter"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/shutdown"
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

	// 3. Configurar topología compartida de RabbitMQ
	if err := setupRabbitMQ(resources.RabbitMQConn); err != nil {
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

	dlqCfg := cfg.GetDeadLetterConfigWithDefaults().ToShared()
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
	specs, err := defaultLaneSpecs(rabbit.EduGoLanes())
	if err != nil {
		resources.Logger.Error("Error resolviendo carriles de RabbitMQ", "error", err.Error())
		log.Fatal(err)
	}
	supervisors := make([]*lane.Supervisor, 0, len(specs))
	queuesByLane := make(map[string]string, len(specs))
	for _, s := range specs {
		queuesByLane[s.name] = s.queue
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
		"review_queue", queuesByLane["review"],
		"prep_queue", queuesByLane["prep"],
		"material_queue", queuesByLane["material"],
		"prefetch_count", prefetchCount,
		"dlq_enabled", dlqCfg.Enabled)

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
	dlxExchange  string
	dlxKey       string
}

func defaultLaneSpecs(lanes []rabbit.Lane) ([]laneSpec, error) {
	byName := make(map[string]rabbit.Lane, len(lanes))
	for _, l := range lanes {
		byName[l.Name] = l
	}
	consumers := []struct{ name, consumer string }{
		{name: "review", consumer: "edugo-worker"},
		{name: "prep", consumer: "edugo-worker-prep"},
		{name: "material", consumer: "edugo-worker-material"},
	}
	specs := make([]laneSpec, 0, len(consumers))
	for _, c := range consumers {
		l, ok := byName[c.name]
		if !ok {
			return nil, fmt.Errorf("missing shared rabbit lane %q", c.name)
		}
		specs = append(specs, laneSpec{
			name:         c.name,
			queue:        l.Queue,
			consumerName: c.consumer,
			dlxExchange:  l.DeadLetterExchange,
			dlxKey:       l.DeadLetterQueue,
		})
	}
	return specs, nil
}

// buildLaneConsumerConfig builds the per-lane RabbitMQ consumer configuration. The queue
// is only transport: the flows retry on the engine, so RabbitMQ never retries (MaxRetries
// is 0 from config.DLQConfig.ToShared) and dead-letters any handler error at once via
// WithTransportHooks.
func buildLaneConsumerConfig(spec laneSpec, prefetchCount int, baseDLQ rabbit.DLQConfig, log logger.Logger) rabbit.ConsumerConfig {
	laneDLQ := baseDLQ
	laneDLQ.DLXExchange = spec.dlxExchange
	laneDLQ.DLXRoutingKey = spec.dlxKey
	return bootstrap.WithTransportHooks(rabbit.ConsumerConfig{
		Name:          spec.consumerName,
		AutoAck:       false,
		PrefetchCount: prefetchCount,
		DLQ:           laneDLQ,
	}, log)
}

// setupRabbitMQ declares the shared RabbitMQ topology (exchanges, queues and bindings)
// defined in rabbit.EduGoLanes().
func setupRabbitMQ(conn *rabbit.Connection) error {
	return conn.EnsureLanes(rabbit.EduGoLanes())
}
