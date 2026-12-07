package lane

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

type recordedLog struct {
	level string
	msg   string
}

type recordingLogger struct {
	mu   sync.Mutex
	logs []recordedLog
}

func (l *recordingLogger) Debug(msg string, _ ...any) {
	l.record("debug", msg)
}

func (l *recordingLogger) Info(msg string, _ ...any) {
	l.record("info", msg)
}

func (l *recordingLogger) Warn(msg string, _ ...any) {
	l.record("warn", msg)
}

func (l *recordingLogger) Error(msg string, _ ...any) {
	l.record("error", msg)
}

func (l *recordingLogger) Fatal(msg string, _ ...any) {
	l.record("fatal", msg)
}

func (l *recordingLogger) With(_ ...any) logger.Logger {
	return l
}

func (l *recordingLogger) Sync() error {
	return nil
}

func (l *recordingLogger) record(level, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.logs = append(l.logs, recordedLog{level: level, msg: msg})
}

func (l *recordingLogger) hasMessage(msg string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, entry := range l.logs {
		if entry.msg == msg {
			return true
		}
	}
	return false
}

type fakeConnection struct {
	closed  atomic.Bool
	onClose func()
}

func (c *fakeConnection) Close() error {
	c.closed.Store(true)
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

type fakeConsumer struct {
	mu         sync.Mutex
	errCh      chan error
	consumeErr error
	waitErr    error
	subCtx     context.Context
	stopCalled atomic.Bool
	waitCalled atomic.Bool
	onConsume  func(ctx context.Context, queueName string)
	onStop     func()
	onWait     func()
}

func newFakeConsumer() *fakeConsumer {
	return &fakeConsumer{
		errCh: make(chan error, 1),
	}
}

func (c *fakeConsumer) ConsumeWithDLQ(ctx context.Context, queueName string, _ rabbit.MessageHandler) error {
	c.mu.Lock()
	c.subCtx = ctx
	err := c.consumeErr
	onConsume := c.onConsume
	c.mu.Unlock()

	if onConsume != nil {
		onConsume(ctx, queueName)
	}
	return err
}

func (c *fakeConsumer) Stop() {
	c.stopCalled.Store(true)
	c.mu.Lock()
	onStop := c.onStop
	c.mu.Unlock()
	if onStop != nil {
		onStop()
	}
}

func (c *fakeConsumer) Wait() error {
	c.waitCalled.Store(true)
	c.mu.Lock()
	onWait := c.onWait
	waitErr := c.waitErr
	c.mu.Unlock()
	if onWait != nil {
		onWait()
	}
	return waitErr
}

func (c *fakeConsumer) Errors() <-chan error {
	return c.errCh
}

func (c *fakeConsumer) context() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.subCtx
}

type subscriptionPair struct {
	conn *fakeConnection
	cons *fakeConsumer
}

type stateEvent struct {
	lane       string
	subscribed bool
}

func waitRecv[T any](t *testing.T, ch <-chan T, desc string) T {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", desc)
		var zero T
		return zero
	}
}

func TestSupervisor_ResubscribesAfterError(t *testing.T) {
	createdCh := make(chan subscriptionPair, 4)
	statesCh := make(chan stateEvent, 8)
	logRec := &recordingLogger{}

	sup := NewSupervisor(SupervisorConfig{
		Lane:         "material",
		Queue:        "material_queue",
		Handler:      func(context.Context, []byte) error { return nil },
		InitialDelay: time.Second,
		MaxDelay:     30 * time.Second,
		Logger:       logRec,
		OnStateChange: func(lane string, subscribed bool) {
			statesCh <- stateEvent{lane: lane, subscribed: subscribed}
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
		Factory: func(context.Context) (Connection, Consumer, error) {
			pair := subscriptionPair{
				conn: &fakeConnection{},
				cons: newFakeConsumer(),
			}
			createdCh <- pair
			return pair.conn, pair.cons, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, sup.Start(ctx))

	first := waitRecv(t, createdCh, "first subscription")
	require.Equal(t, stateEvent{lane: "material", subscribed: true}, waitRecv(t, statesCh, "initial subscribed state"))

	first.cons.errCh <- errors.New("channel closed")

	second := waitRecv(t, createdCh, "second subscription after error")
	require.NotSame(t, first.conn, second.conn)
	require.NotSame(t, first.cons, second.cons)
	require.True(t, first.conn.closed.Load(), "old connection must be closed")
	require.True(t, first.cons.stopCalled.Load(), "old consumer must be stopped")

	require.Equal(t, stateEvent{lane: "material", subscribed: false}, waitRecv(t, statesCh, "unsubscribed state"))
	require.Equal(t, stateEvent{lane: "material", subscribed: true}, waitRecv(t, statesCh, "restored state"))

	require.NoError(t, sup.Shutdown(context.Background(), false))
	require.True(t, logRec.hasMessage(SubscriptionLostLogMessage))
	require.True(t, logRec.hasMessage(SubscriptionRestoredLogMessage))
}

func TestSupervisor_CancelsOldSubscriptionContext(t *testing.T) {
	createdCh := make(chan subscriptionPair, 4)
	oldCtxCanceledOnResub := make(chan bool, 1)

	var mu sync.Mutex
	var prevCons *fakeConsumer

	sup := NewSupervisor(SupervisorConfig{
		Lane:         "review",
		Queue:        "review_queue",
		Handler:      func(context.Context, []byte) error { return nil },
		InitialDelay: time.Second,
		MaxDelay:     30 * time.Second,
		Logger:       &recordingLogger{},
		Sleep:        func(context.Context, time.Duration) error { return nil },
		Factory: func(context.Context) (Connection, Consumer, error) {
			mu.Lock()
			if prevCons != nil {
				ctx := prevCons.context()
				oldCtxCanceledOnResub <- (ctx != nil && ctx.Err() != nil)
			}
			pair := subscriptionPair{
				conn: &fakeConnection{},
				cons: newFakeConsumer(),
			}
			prevCons = pair.cons
			mu.Unlock()

			createdCh <- pair
			return pair.conn, pair.cons, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, sup.Start(ctx))
	first := waitRecv(t, createdCh, "first subscription")
	firstCtx := first.cons.context()
	require.NotNil(t, firstCtx)
	require.NoError(t, firstCtx.Err())

	first.cons.errCh <- errors.New("broker reset")

	require.True(t, waitRecv(t, oldCtxCanceledOnResub, "old context check"), "old subscription context must be canceled before opening a new one")
	second := waitRecv(t, createdCh, "second subscription")
	require.NotNil(t, second.cons.context())
	require.NoError(t, second.cons.context().Err())

	require.NoError(t, sup.Shutdown(context.Background(), false))
}

func TestSupervisor_NeverTwoLiveConsumers(t *testing.T) {
	createdCh := make(chan subscriptionPair, 6)
	var live atomic.Int32
	var maxLive atomic.Int32
	var mu sync.Mutex
	var prevPair *subscriptionPair
	overlapErrors := make(chan string, 4)

	sup := NewSupervisor(SupervisorConfig{
		Lane:         "prep",
		Queue:        "prep_queue",
		Handler:      func(context.Context, []byte) error { return nil },
		InitialDelay: time.Second,
		MaxDelay:     30 * time.Second,
		Logger:       &recordingLogger{},
		Sleep:        func(context.Context, time.Duration) error { return nil },
		Factory: func(context.Context) (Connection, Consumer, error) {
			mu.Lock()
			if prevPair != nil {
				if !prevPair.conn.closed.Load() {
					overlapErrors <- "previous connection not closed before Factory"
				}
				if !prevPair.cons.stopCalled.Load() {
					overlapErrors <- "previous consumer not stopped before Factory"
				}
				if prevCtx := prevPair.cons.context(); prevCtx == nil || prevCtx.Err() == nil {
					overlapErrors <- "previous subscription context not canceled before Factory"
				}
			}
			cons := newFakeConsumer()
			cons.onConsume = func(context.Context, string) {
				cur := live.Add(1)
				for {
					m := maxLive.Load()
					if cur <= m || maxLive.CompareAndSwap(m, cur) {
						break
					}
				}
			}
			cons.onStop = func() {
				live.Add(-1)
			}
			pair := subscriptionPair{
				conn: &fakeConnection{},
				cons: cons,
			}
			prevPair = &pair
			mu.Unlock()

			createdCh <- pair
			return pair.conn, pair.cons, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, sup.Start(ctx))
	cur := waitRecv(t, createdCh, "subscription 1")

	for i := 0; i < 3; i++ {
		cur.cons.errCh <- errors.New("channel closed")
		cur = waitRecv(t, createdCh, "resubscription")
	}

	require.NoError(t, sup.Shutdown(context.Background(), false))
	close(overlapErrors)
	for msg := range overlapErrors {
		t.Fatal(msg)
	}
	require.Equal(t, int32(1), maxLive.Load())
	require.Equal(t, int32(0), live.Load())
}

func TestSupervisor_BacksOffOnDialFailure(t *testing.T) {
	createdCh := make(chan subscriptionPair, 4)
	var delaysMu sync.Mutex
	var delays []time.Duration
	var factoryCalls atomic.Int32

	sup := NewSupervisor(SupervisorConfig{
		Lane:         "material",
		Queue:        "material_queue",
		Handler:      func(context.Context, []byte) error { return nil },
		InitialDelay: 1 * time.Second,
		MaxDelay:     30 * time.Second,
		Logger:       &recordingLogger{},
		Sleep: func(_ context.Context, d time.Duration) error {
			delaysMu.Lock()
			delays = append(delays, d)
			delaysMu.Unlock()
			return nil
		},
		Factory: func(context.Context) (Connection, Consumer, error) {
			call := factoryCalls.Add(1)
			if call >= 2 && call <= 7 {
				return nil, nil, errors.New("dial failed")
			}
			pair := subscriptionPair{
				conn: &fakeConnection{},
				cons: newFakeConsumer(),
			}
			createdCh <- pair
			return pair.conn, pair.cons, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, sup.Start(ctx))
	first := waitRecv(t, createdCh, "first subscription")

	first.cons.errCh <- errors.New("connection lost")
	_ = waitRecv(t, createdCh, "recovered subscription after dial failures")

	require.NoError(t, sup.Shutdown(context.Background(), false))

	delaysMu.Lock()
	got := append([]time.Duration(nil), delays...)
	delaysMu.Unlock()

	expected := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	require.Equal(t, expected, got)
}

func TestSupervisor_StopDoesNotResubscribe(t *testing.T) {
	var factoryCalls atomic.Int32
	createdCh := make(chan subscriptionPair, 4)

	sup := NewSupervisor(SupervisorConfig{
		Lane:         "review",
		Queue:        "review_queue",
		Handler:      func(context.Context, []byte) error { return nil },
		InitialDelay: time.Second,
		MaxDelay:     30 * time.Second,
		Logger:       &recordingLogger{},
		Sleep:        func(context.Context, time.Duration) error { return nil },
		Factory: func(context.Context) (Connection, Consumer, error) {
			factoryCalls.Add(1)
			cons := newFakeConsumer()
			conn := &fakeConnection{
				// Simulate real RabbitMQ behavior: closing the connection causes Errors() to fire.
				onClose: func() {
					select {
					case cons.errCh <- errors.New("connection closed on shutdown"):
					default:
					}
				},
			}
			pair := subscriptionPair{conn: conn, cons: cons}
			createdCh <- pair
			return conn, cons, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, sup.Start(ctx))
	_ = waitRecv(t, createdCh, "first subscription")

	require.NoError(t, sup.Shutdown(context.Background(), false))
	require.Equal(t, int32(1), factoryCalls.Load(), "shutdown must not trigger resubscription")
}

func TestSupervisor_FirstSubscribeErrorIsReturned(t *testing.T) {
	t.Run("factory error", func(t *testing.T) {
		expectedErr := errors.New("initial dial refused")
		var factoryCalls atomic.Int32

		sup := NewSupervisor(SupervisorConfig{
			Lane:         "material",
			Queue:        "material_queue",
			Handler:      func(context.Context, []byte) error { return nil },
			InitialDelay: time.Second,
			MaxDelay:     30 * time.Second,
			Logger:       &recordingLogger{},
			Sleep:        func(context.Context, time.Duration) error { return nil },
			Factory: func(context.Context) (Connection, Consumer, error) {
				factoryCalls.Add(1)
				return nil, nil, expectedErr
			},
		})

		err := sup.Start(context.Background())
		require.ErrorIs(t, err, expectedErr)
		require.Equal(t, int32(1), factoryCalls.Load())
	})

	t.Run("consume error", func(t *testing.T) {
		expectedErr := errors.New("queue missing")
		var factoryCalls atomic.Int32
		conn := &fakeConnection{}
		cons := newFakeConsumer()
		cons.consumeErr = expectedErr

		sup := NewSupervisor(SupervisorConfig{
			Lane:         "material",
			Queue:        "material_queue",
			Handler:      func(context.Context, []byte) error { return nil },
			InitialDelay: time.Second,
			MaxDelay:     30 * time.Second,
			Logger:       &recordingLogger{},
			Sleep:        func(context.Context, time.Duration) error { return nil },
			Factory: func(context.Context) (Connection, Consumer, error) {
				factoryCalls.Add(1)
				return conn, cons, nil
			},
		})

		err := sup.Start(context.Background())
		require.ErrorIs(t, err, expectedErr)
		require.Equal(t, int32(1), factoryCalls.Load())
		require.True(t, conn.closed.Load(), "connection must be closed if initial ConsumeWithDLQ fails")
	})
}

func TestSupervisor_ShutdownClosesBeforeCancel(t *testing.T) {
	for _, waitForMessages := range []bool{false, true} {
		name := "without_wait"
		if waitForMessages {
			name = "with_wait"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var events []string
			var subCtxDuringCloseErr error

			cons := newFakeConsumer()
			conn := &fakeConnection{
				onClose: func() {
					mu.Lock()
					if ctx := cons.context(); ctx != nil {
						subCtxDuringCloseErr = ctx.Err()
					}
					events = append(events, "conn.Close")
					mu.Unlock()
				},
			}
			cons.onStop = func() {
				mu.Lock()
				ctx := cons.context()
				if ctx != nil && ctx.Err() != nil {
					events = append(events, "ctx.Canceled")
				}
				events = append(events, "consumer.Stop")
				mu.Unlock()
			}
			cons.onWait = func() {
				mu.Lock()
				events = append(events, "consumer.Wait")
				mu.Unlock()
			}

			sup := NewSupervisor(SupervisorConfig{
				Lane:         "review",
				Queue:        "review_queue",
				Handler:      func(context.Context, []byte) error { return nil },
				InitialDelay: time.Second,
				MaxDelay:     30 * time.Second,
				Logger:       &recordingLogger{},
				Sleep:        func(context.Context, time.Duration) error { return nil },
				Factory: func(context.Context) (Connection, Consumer, error) {
					return conn, cons, nil
				},
			})

			require.NoError(t, sup.Start(context.Background()))
			require.NoError(t, sup.Shutdown(context.Background(), waitForMessages))

			mu.Lock()
			gotEvents := append([]string(nil), events...)
			closeErr := subCtxDuringCloseErr
			mu.Unlock()

			require.NoError(t, closeErr, "subscription context must still be active when connection is closed")
			expected := []string{"conn.Close", "ctx.Canceled", "consumer.Stop"}
			if waitForMessages {
				expected = append(expected, "consumer.Wait")
			}
			require.Equal(t, expected, gotEvents)
		})
	}
}

func TestSupervisor_ShutdownWaitErrorLogging(t *testing.T) {
	for _, tc := range []struct {
		name     string
		waitErr  error
		wantWarn bool
	}{
		{name: "expected channel close suppressed", waitErr: errors.New(expectedShutdownChannelClosedMsg), wantWarn: false},
		{name: "wrapped amqp.ErrClosed suppressed", waitErr: fmt.Errorf("canal cerrado al apagar: %w", amqp.ErrClosed), wantWarn: false},
		{name: "unexpected wait error logged", waitErr: errors.New("unexpected wait failure"), wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logRec := &recordingLogger{}
			cons := newFakeConsumer()
			conn := &fakeConnection{onClose: func() {
				cons.mu.Lock()
				cons.waitErr = tc.waitErr
				cons.mu.Unlock()
			}}
			sup := NewSupervisor(SupervisorConfig{
				Lane: "review", Queue: "review_queue",
				Handler: func(context.Context, []byte) error { return nil },
				Logger:  logRec,
				Factory: func(context.Context) (Connection, Consumer, error) { return conn, cons, nil },
			})
			require.NoError(t, sup.Start(context.Background()))
			require.NoError(t, sup.Shutdown(context.Background(), true))
			require.True(t, cons.waitCalled.Load())
			require.Equal(t, tc.wantWarn, logRec.hasMessage(shutdownWaitWarnMessage))
		})
	}
}
