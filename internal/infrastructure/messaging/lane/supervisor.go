package lane

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	amqp "github.com/rabbitmq/amqp091-go"
)

// Mensajes estables de ciclo de vida de suscripción por carril.
const (
	SubscriptionLostLogMessage     = "suscripción de carril perdida; se volverá a suscribir"
	SubscriptionRestoredLogMessage = "suscripción de carril restablecida"
)

const (
	// expectedShutdownChannelClosedMsg proviene de edugo-shared/messaging/rabbit@v0.900.2
	// (consumer_dlq.go:93 en (*RabbitMQConsumer).ConsumeWithDLQ y consumer.go:97 en
	// (*RabbitMQConsumer).Consume). Si shared cambia este literal, volverá a emitirse el
	// Warn en cada apagado limpio.
	expectedShutdownChannelClosedMsg = "message channel closed unexpectedly"
	shutdownWaitWarnMessage          = "Error esperando mensajes del carril al apagar"
)

const (
	defaultInitialDelay = 1 * time.Second
	defaultMaxDelay     = 30 * time.Second
)

// Connection abstrae la conexión subyacente del carril para poder cerrarla en
// re-suscripciones y apagado.
type Connection interface {
	Close() error
}

// Consumer abstrae el consumidor de RabbitMQ que supervisa el carril.
type Consumer interface {
	ConsumeWithDLQ(ctx context.Context, queueName string, handler rabbit.MessageHandler) error
	Stop()
	Wait() error
	Errors() <-chan error
}

// SupervisorConfig configura el supervisor de un carril de consumo.
type SupervisorConfig struct {
	Lane          string
	Queue         string
	Handler       rabbit.MessageHandler
	Factory       func(ctx context.Context) (Connection, Consumer, error)
	InitialDelay  time.Duration
	MaxDelay      time.Duration
	Logger        logger.Logger
	OnStateChange func(lane string, subscribed bool)
	Sleep         func(ctx context.Context, d time.Duration) error
}

// Supervisor mantiene vivo el consumo de un carril abriendo una conexión y un
// consumidor nuevos cuando el broker cierra el canal o la conexión.
type Supervisor struct {
	cfg    SupervisorConfig
	logger logger.Logger

	mu         sync.Mutex
	started    bool
	stopping   bool
	conn       Connection
	consumer   Consumer
	subCancel  context.CancelFunc
	loopCancel context.CancelFunc
	loopDone   chan struct{}
}

type nopLogger struct{}

func (nopLogger) Debug(string, ...any)        {}
func (nopLogger) Info(string, ...any)         {}
func (nopLogger) Warn(string, ...any)         {}
func (nopLogger) Error(string, ...any)        {}
func (nopLogger) Fatal(string, ...any)        {}
func (l nopLogger) With(...any) logger.Logger { return l }
func (nopLogger) Sync() error                 { return nil }

// NewRabbitFactory devuelve una fábrica que crea una conexión y un consumidor
// independientes en cada intento de suscripción.
func NewRabbitFactory(url string, cfg rabbit.ConsumerConfig) func(ctx context.Context) (Connection, Consumer, error) {
	return func(ctx context.Context) (Connection, Consumer, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		conn, err := rabbit.Connect(url)
		if err != nil {
			return nil, nil, err
		}

		consumer, ok := rabbit.NewConsumer(conn, cfg).(*rabbit.RabbitMQConsumer)
		if !ok {
			_ = conn.Close()
			return nil, nil, fmt.Errorf("unexpected RabbitMQ consumer type")
		}

		return conn, consumer, nil
	}
}

// NewSupervisor crea un supervisor para un carril con valores por defecto
// seguros en espera exponencial, reloj y logger.
func NewSupervisor(cfg SupervisorConfig) *Supervisor {
	if cfg.InitialDelay <= 0 {
		cfg.InitialDelay = defaultInitialDelay
	}
	if cfg.MaxDelay < cfg.InitialDelay {
		if defaultMaxDelay >= cfg.InitialDelay {
			cfg.MaxDelay = defaultMaxDelay
		} else {
			cfg.MaxDelay = cfg.InitialDelay
		}
	}
	if cfg.Sleep == nil {
		cfg.Sleep = defaultSleep
	}

	log := cfg.Logger
	if log == nil {
		log = nopLogger{}
	}

	return &Supervisor{
		cfg:    cfg,
		logger: log,
	}
}

// Start realiza la primera suscripción de forma síncrona y, si tiene éxito,
// inicia el bucle que vigila Errors() para re-suscribir ante cierres del broker.
func (s *Supervisor) Start(ctx context.Context) error {
	if s.cfg.Factory == nil {
		return errors.New("lane supervisor factory is required")
	}
	if s.cfg.Handler == nil {
		return errors.New("lane supervisor handler is required")
	}
	if s.cfg.Queue == "" {
		return errors.New("lane supervisor queue is required")
	}

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("lane supervisor already started")
	}
	s.mu.Unlock()

	loopCtx, loopCancel := context.WithCancel(ctx)
	conn, cons, subCancel, err := s.subscribeOnce(loopCtx)
	if err != nil {
		loopCancel()
		return err
	}

	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		closeSubscription(conn, cons, subCancel, true)
		loopCancel()
		return context.Canceled
	}
	s.started = true
	s.conn = conn
	s.consumer = cons
	s.subCancel = subCancel
	s.loopCancel = loopCancel
	s.loopDone = make(chan struct{})
	s.mu.Unlock()

	s.notifyState(true)
	go s.run(loopCtx)
	return nil
}

// Shutdown detiene el supervisor sin re-suscribir. Cierra la conexión antes de
// cancelar el contexto de la suscripción (decisión 12) para evitar enviar a la
// cola muerta los mensajes que esperaban en la puerta local.
func (s *Supervisor) Shutdown(ctx context.Context, waitForMessages bool) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	alreadyStopping := s.stopping
	s.stopping = true
	conn := s.conn
	cons := s.consumer
	subCancel := s.subCancel
	loopCancel := s.loopCancel
	loopDone := s.loopDone
	s.conn = nil
	s.consumer = nil
	s.subCancel = nil
	s.mu.Unlock()

	if !alreadyStopping {
		closeSubscription(conn, cons, subCancel, true)
		if loopCancel != nil {
			loopCancel()
		}
		if cons != nil {
			if waitForMessages {
				if err := cons.Wait(); err != nil && !isExpectedShutdownWaitErr(err) {
					s.logger.Warn(shutdownWaitWarnMessage,
						"lane", s.cfg.Lane,
						"queue", s.cfg.Queue,
						"error", err.Error())
				}
			}
			s.notifyState(false)
		}
	}

	if loopDone != nil {
		select {
		case <-loopDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *Supervisor) run(loopCtx context.Context) {
	defer close(s.loopDone)

	for {
		cons := s.currentConsumer()
		if cons == nil || s.isStopping() {
			return
		}

		select {
		case <-loopCtx.Done():
			if !s.isStopping() {
				conn, activeCons, subCancel := s.takeSubscription()
				if activeCons != nil {
					closeSubscription(conn, activeCons, subCancel, true)
					s.notifyState(false)
				}
			}
			return

		case err, ok := <-cons.Errors():
			if s.isStopping() || loopCtx.Err() != nil {
				return
			}

			s.notifyState(false)
			errMsg := ""
			if ok && err != nil {
				errMsg = err.Error()
			}
			s.logger.Warn(SubscriptionLostLogMessage,
				"lane", s.cfg.Lane,
				"queue", s.cfg.Queue,
				"error", errMsg)

			conn, activeCons, subCancel := s.takeSubscription()
			if activeCons != nil {
				closeSubscription(conn, activeCons, subCancel, false)
				_ = activeCons.Wait()
			}

			if !s.resubscribe(loopCtx) {
				return
			}
		}
	}
}

func (s *Supervisor) resubscribe(loopCtx context.Context) bool {
	delay := s.cfg.InitialDelay

	for {
		if s.isStopping() || loopCtx.Err() != nil {
			return false
		}

		if err := s.cfg.Sleep(loopCtx, delay); err != nil {
			return false
		}

		if s.isStopping() || loopCtx.Err() != nil {
			return false
		}

		conn, cons, subCancel, err := s.subscribeOnce(loopCtx)
		if err != nil {
			s.logger.Warn("Reintento de suscripción de carril fallido",
				"lane", s.cfg.Lane,
				"queue", s.cfg.Queue,
				"delay", delay.String(),
				"error", err.Error())
			delay *= 2
			if delay > s.cfg.MaxDelay {
				delay = s.cfg.MaxDelay
			}
			continue
		}

		s.mu.Lock()
		if s.stopping || loopCtx.Err() != nil {
			s.mu.Unlock()
			closeSubscription(conn, cons, subCancel, true)
			return false
		}
		s.conn = conn
		s.consumer = cons
		s.subCancel = subCancel
		s.mu.Unlock()

		s.notifyState(true)
		s.logger.Info(SubscriptionRestoredLogMessage,
			"lane", s.cfg.Lane,
			"queue", s.cfg.Queue)
		return true
	}
}

func (s *Supervisor) subscribeOnce(parentCtx context.Context) (Connection, Consumer, context.CancelFunc, error) {
	conn, cons, err := s.cfg.Factory(parentCtx)
	if err != nil {
		return nil, nil, nil, err
	}

	subCtx, subCancel := context.WithCancel(parentCtx)
	if err := cons.ConsumeWithDLQ(subCtx, s.cfg.Queue, s.cfg.Handler); err != nil {
		subCancel()
		if conn != nil {
			_ = conn.Close()
		}
		return nil, nil, nil, err
	}

	return conn, cons, subCancel, nil
}

func (s *Supervisor) currentConsumer() Consumer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.consumer
}

func (s *Supervisor) takeSubscription() (Connection, Consumer, context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	conn := s.conn
	cons := s.consumer
	subCancel := s.subCancel
	s.conn = nil
	s.consumer = nil
	s.subCancel = nil
	return conn, cons, subCancel
}

func (s *Supervisor) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

func (s *Supervisor) notifyState(subscribed bool) {
	if s.cfg.OnStateChange != nil {
		s.cfg.OnStateChange(s.cfg.Lane, subscribed)
	}
}

// closeSubscription cierra la suscripción activa. Cuando closeConnFirst es true
// (apagado controlado), cierra la conexión antes de cancelar el contexto; tras
// un error del canal, cancela y detiene el consumidor antes de cerrar la conexión.
func closeSubscription(conn Connection, cons Consumer, subCancel context.CancelFunc, closeConnFirst bool) {
	if closeConnFirst {
		if conn != nil {
			_ = conn.Close()
		}
		if subCancel != nil {
			subCancel()
		}
		if cons != nil {
			cons.Stop()
		}
		return
	}

	if subCancel != nil {
		subCancel()
	}
	if cons != nil {
		cons.Stop()
	}
	if conn != nil {
		_ = conn.Close()
	}
}

// isExpectedShutdownWaitErr indica si el error de Wait proviene del cierre propio de la
// conexión antes de cancelar el consumidor durante un apagado controlado.
func isExpectedShutdownWaitErr(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, amqp.ErrClosed) {
		return true
	}
	return strings.Contains(err.Error(), expectedShutdownChannelClosedMsg)
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
