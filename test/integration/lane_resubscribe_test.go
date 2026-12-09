//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	"github.com/EduGoGroup/edugo-shared/testing/containers"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/messaging/lane"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

func TestShared_RecallOnSameConnectionFailsAfterChannelClose(t *testing.T) {
	SkipIfIntegrationTestsDisabled(t)

	ctx := context.Background()

	cfg := containers.NewConfig().
		WithRabbitMQ(&containers.RabbitConfig{
			Username: "edugo_user",
			Password: "edugo_pass",
		}).
		Build()

	manager, err := containers.GetManager(t, cfg)
	require.NoError(t, err)

	rabbitMQ := manager.RabbitMQ()
	require.NotNil(t, rabbitMQ)

	connURL, err := rabbitMQ.ConnectionString(ctx)
	require.NoError(t, err)

	conn, err := rabbit.Connect(connURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	queue, err := conn.DeclareQueue(rabbit.QueueConfig{
		Name:       "test_shared_recall_channel_close",
		Durable:    false,
		AutoDelete: true,
	})
	require.NoError(t, err)

	consumer, ok := rabbit.NewConsumer(conn, rabbit.ConsumerConfig{
		Name:          "test-shared-recall",
		AutoAck:       false,
		PrefetchCount: 5,
		DLQ:           rabbit.DefaultDLQConfig(),
	}).(*rabbit.RabbitMQConsumer)
	require.True(t, ok)

	consumeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	noopHandler := func(context.Context, []byte) error {
		return nil
	}

	err = consumer.ConsumeWithDLQ(consumeCtx, queue.Name, noopHandler)
	require.NoError(t, err)

	ch := conn.GetChannel()
	require.NotNil(t, ch)

	// Force a RabbitMQ channel exception by acking a non-existent delivery tag.
	err = ch.Ack(999999, false)
	require.NoError(t, err)

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()

	select {
	case consumeErr := <-consumer.Errors():
		require.Error(t, consumeErr)
		t.Logf("received expected consumer error after channel close: %v", consumeErr)
	case <-timer.C:
		t.Fatal("timed out waiting for consumer.Errors() after channel close")
	}

	require.Eventually(t, func() bool {
		return !consumer.IsRunning()
	}, 5*time.Second, 5*time.Millisecond, "consumer must drop running after channel close")

	secondErr := consumer.ConsumeWithDLQ(consumeCtx, queue.Name, noopHandler)
	require.Error(t, secondErr, "expected second ConsumeWithDLQ on the same Connection to fail after channel close")
	require.ErrorIs(t, secondErr, amqp.ErrClosed, "expected closed-channel error, got: %v", secondErr)
	require.ErrorContains(t, secondErr, "QoS", "expected QoS failure on closed channel, got: %v", secondErr)
	require.ErrorContains(t, secondErr, "channel/connection is not open", "expected closed-channel text, got: %v", secondErr)
	t.Logf("second ConsumeWithDLQ failed as expected: %v", secondErr)
}

func discardLogger() logger.Logger {
	return logger.NewSlogAdapter(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func startRabbitContainerURL(t *testing.T, ctx context.Context) string {
	t.Helper()

	cfg := containers.NewConfig().
		WithRabbitMQ(&containers.RabbitConfig{
			Username: "edugo_user",
			Password: "edugo_pass",
		}).
		Build()

	manager, err := containers.GetManager(t, cfg)
	require.NoError(t, err)

	rabbitMQ := manager.RabbitMQ()
	require.NotNil(t, rabbitMQ)

	connURL, err := rabbitMQ.ConnectionString(ctx)
	require.NoError(t, err)
	return connURL
}

func TestLane_ChannelCloseResubscribes(t *testing.T) {
	SkipIfIntegrationTestsDisabled(t)

	ctx := context.Background()
	connURL := startRabbitContainerURL(t, ctx)

	setupConn, err := rabbit.Connect(connURL)
	require.NoError(t, err)
	defer func() { _ = setupConn.Close() }()

	const (
		qName   = "test_lane_resubscribe_q"
		dlxName = "test_lane_resubscribe_dlx"
		dlqName = "test_lane_resubscribe_dlq"
	)

	_, err = setupConn.DeclareQueue(rabbit.QueueConfig{
		Name:       qName,
		Durable:    false,
		AutoDelete: false,
	})
	require.NoError(t, err)
	defer func() {
		ch := setupConn.GetChannel()
		if ch != nil {
			_, _ = ch.QueueDelete(qName, false, false, false)
			_, _ = ch.QueueDelete(dlqName, false, false, false)
			_ = ch.ExchangeDelete(dlxName, false, false)
		}
	}()

	consumerCfg := rabbit.ConsumerConfig{
		Name:          "test-lane-resubscribe",
		AutoAck:       false,
		PrefetchCount: 5,
		DLQ: rabbit.DLQConfig{
			Enabled:               true,
			MaxRetries:            3,
			RetryDelay:            100 * time.Millisecond,
			DLXExchange:           dlxName,
			DLXRoutingKey:         dlqName,
			UseExponentialBackoff: true,
		},
	}

	connsCh := make(chan *rabbit.Connection, 4)
	var factoryCalls atomic.Int32
	var allowFinish atomic.Bool
	inFlightCh := make(chan struct{}, 4)
	retriesCh := make(chan int, 4)

	baseFactory := lane.NewRabbitFactory(connURL, consumerCfg)
	factory := func(fCtx context.Context) (lane.Connection, lane.Consumer, error) {
		conn, cons, fErr := baseFactory(fCtx)
		if fErr != nil {
			return nil, nil, fErr
		}
		if factoryCalls.Add(1) >= 2 {
			allowFinish.Store(true)
		}
		if rconn, ok := conn.(*rabbit.Connection); ok {
			connsCh <- rconn
		}
		return conn, cons, nil
	}

	handler := func(hCtx context.Context, _ []byte) error {
		if !allowFinish.Load() {
			inFlightCh <- struct{}{}
			<-hCtx.Done()
			return hCtx.Err()
		}
		info, ok := rabbit.DeliveryFromContext(hCtx)
		if !ok {
			return fmt.Errorf("missing delivery info in context")
		}
		retriesCh <- info.Retry
		return nil
	}

	sup := lane.NewSupervisor(lane.SupervisorConfig{
		Lane:         "resubscribe-test",
		Queue:        qName,
		Handler:      handler,
		Factory:      factory,
		InitialDelay: 50 * time.Millisecond,
		MaxDelay:     200 * time.Millisecond,
		Logger:       discardLogger(),
	})

	require.NoError(t, sup.Start(ctx))
	defer func() { _ = sup.Shutdown(context.Background(), true) }()

	var conn1 *rabbit.Connection
	select {
	case conn1 = <-connsCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for initial connection")
	}

	pubCh := setupConn.GetChannel()
	for i := 0; i < 2; i++ {
		err = pubCh.PublishWithContext(ctx, "", qName, false, false, amqp.Publishing{
			ContentType: "application/json",
			Body:        []byte(fmt.Sprintf(`{"seq":%d}`, i+1)),
		})
		require.NoError(t, err)
	}

	for i := 0; i < 2; i++ {
		select {
		case <-inFlightCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for unacked message %d on first connection", i+1)
		}
	}

	// Force channel exception on active connection.
	require.NoError(t, conn1.GetChannel().Ack(999999, false))

	var conn2 *rabbit.Connection
	select {
	case conn2 = <-connsCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for supervisor to resubscribe on a new connection")
	}
	require.NotSame(t, conn1, conn2)

	for i := 0; i < 2; i++ {
		select {
		case retry := <-retriesCh:
			require.Equal(t, 0, retry, "redelivered message after channel close must have Retry=0")
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for redelivered message %d on new connection", i+1)
		}
	}

	require.NoError(t, sup.Shutdown(ctx, true))

	dlqInfo, err := setupConn.GetChannel().QueueDeclarePassive(dlqName, false, false, false, false, nil)
	require.NoError(t, err)
	require.Equal(t, 0, dlqInfo.Messages, "DLQ must remain empty after channel close resubscription")
}

func TestLane_GatedMessagesNeverDeadLetter(t *testing.T) {
	SkipIfIntegrationTestsDisabled(t)

	ctx := context.Background()
	connURL := startRabbitContainerURL(t, ctx)

	setupConn, err := rabbit.Connect(connURL)
	require.NoError(t, err)
	defer func() { _ = setupConn.Close() }()

	const (
		qName   = "test_lane_gated_q"
		dlxName = "test_lane_gated_dlx"
		dlqName = "test_lane_gated_dlq"
	)

	_, err = setupConn.DeclareQueue(rabbit.QueueConfig{
		Name:       qName,
		Durable:    false,
		AutoDelete: false,
	})
	require.NoError(t, err)
	defer func() {
		ch := setupConn.GetChannel()
		if ch != nil {
			_, _ = ch.QueueDelete(qName, false, false, false)
			_, _ = ch.QueueDelete(dlqName, false, false, false)
			_ = ch.ExchangeDelete(dlxName, false, false)
		}
	}()

	gate := readiness.NewGate(readiness.GateConfig{
		Logger: discardLogger(),
	})
	require.False(t, gate.IsOpen(), "gate must start closed")

	var retryCount atomic.Int32
	var dlqCount atomic.Int32

	consumerCfg := rabbit.ConsumerConfig{
		Name:          "test-lane-gated",
		AutoAck:       false,
		PrefetchCount: 5,
		DLQ: rabbit.DLQConfig{
			Enabled:               true,
			MaxRetries:            3,
			RetryDelay:            30 * time.Millisecond,
			DLXExchange:           dlxName,
			DLXRoutingKey:         dlqName,
			UseExponentialBackoff: true,
		},
		OnRetry: func(rabbit.FailureEvent) {
			retryCount.Add(1)
		},
		OnDeadLetter: func(rabbit.FailureEvent) {
			dlqCount.Add(1)
		},
	}

	startedCh := make(chan struct{}, 3)
	ackedCh := make(chan string, 3)

	handler := func(hCtx context.Context, body []byte) error {
		startedCh <- struct{}{}
		if gErr := gate.Wait(hCtx); gErr != nil {
			return gErr
		}
		ackedCh <- string(body)
		return nil
	}

	sup := lane.NewSupervisor(lane.SupervisorConfig{
		Lane:         "gated-test",
		Queue:        qName,
		Handler:      handler,
		Factory:      lane.NewRabbitFactory(connURL, consumerCfg),
		InitialDelay: 50 * time.Millisecond,
		MaxDelay:     200 * time.Millisecond,
		Logger:       discardLogger(),
	})

	require.NoError(t, sup.Start(ctx))
	defer func() { _ = sup.Shutdown(context.Background(), true) }()

	pubCh := setupConn.GetChannel()
	for i := 0; i < 3; i++ {
		err = pubCh.PublishWithContext(ctx, "", qName, false, false, amqp.Publishing{
			ContentType: "application/json",
			Body:        []byte(fmt.Sprintf(`{"msg":%d}`, i+1)),
		})
		require.NoError(t, err)
	}

	for i := 0; i < 3; i++ {
		select {
		case <-startedCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for gated message %d to enter handler", i+1)
		}
	}

	// Wait longer than the full compressed retry ladder (30ms + 60ms + 120ms = 210ms).
	ladderWait := time.NewTimer(600 * time.Millisecond)
	defer ladderWait.Stop()
	<-ladderWait.C

	require.Equal(t, int32(0), retryCount.Load(), "gated messages must not trigger retries while paused")
	require.Equal(t, int32(0), dlqCount.Load(), "gated messages must not dead-letter while paused")

	dlqInfo, err := setupConn.GetChannel().QueueDeclarePassive(dlqName, false, false, false, false, nil)
	require.NoError(t, err)
	require.Equal(t, 0, dlqInfo.Messages, "DLQ must be empty while gate is closed")

	gate.Open()

	for i := 0; i < 3; i++ {
		select {
		case <-ackedCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for message %d to finish after gate opened", i+1)
		}
	}

	require.NoError(t, sup.Shutdown(ctx, true))
	require.Equal(t, int32(0), retryCount.Load())
	require.Equal(t, int32(0), dlqCount.Load())

	dlqInfo, err = setupConn.GetChannel().QueueDeclarePassive(dlqName, false, false, false, false, nil)
	require.NoError(t, err)
	require.Equal(t, 0, dlqInfo.Messages)

	// The main queue is not asserted empty here: Shutdown closes the connection
	// first (decision 12), so a message whose handler returned but whose ack was
	// not sent yet is redelivered. That is at-least-once delivery, not a failure.
}
