//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	"github.com/EduGoGroup/edugo-worker/internal/bootstrap"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/messaging/lane"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

// transportLanes are the three lanes of the worker, with the consumer name each one uses.
var transportLanes = []struct{ name, consumer string }{
	{name: "review", consumer: "edugo-worker"},
	{name: "prep", consumer: "edugo-worker-prep"},
	{name: "material", consumer: "edugo-worker-material"},
}

// laneTransportConfig builds a lane's consumer configuration the way the worker does:
// the dead-letter settings come from the worker's own config (config.DLQConfig.ToShared,
// which fixes MaxRetries to 0) and the hooks from bootstrap.WithTransportHooks. Only the
// names of the dead-letter exchange and queue are the test's.
func laneTransportConfig(consumer, dlxName, dlqName string) rabbit.ConsumerConfig {
	dlq := (&config.Config{}).GetDeadLetterConfigWithDefaults()
	dlq.DLXExchange = dlxName
	dlq.DLXRoutingKey = dlqName
	return bootstrap.WithTransportHooks(rabbit.ConsumerConfig{
		Name:          consumer,
		AutoAck:       false,
		PrefetchCount: 1,
		DLQ:           dlq.ToShared(),
	}, discardLogger())
}

// TestLane_UnreadableDeadLettersAtOnce: in the three lanes, a handler error dead-letters
// the message on its first delivery, with x-retry-count 0 and x-dead-reason permanent.
func TestLane_UnreadableDeadLettersAtOnce(t *testing.T) {
	SkipIfIntegrationTestsDisabled(t)

	ctx := context.Background()
	connURL := startRabbitContainerURL(t, ctx)

	setupConn, err := rabbit.Connect(connURL)
	require.NoError(t, err)
	defer func() { _ = setupConn.Close() }()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	for _, tl := range transportLanes {
		t.Run(tl.name, func(t *testing.T) {
			qName := "test_transport_" + tl.name + "_q_" + suffix
			dlxName := "test_transport_" + tl.name + "_dlx_" + suffix
			dlqName := "test_transport_" + tl.name + "_dlq_" + suffix
			defer declareTestQueues(t, setupConn, qName, dlxName, dlqName)()

			var calls atomic.Int32
			handler := func(context.Context, []byte) error {
				calls.Add(1)
				return errors.New("unreadable message")
			}

			sup := lane.NewSupervisor(lane.SupervisorConfig{
				Lane:         tl.name,
				Queue:        qName,
				Handler:      handler,
				Factory:      lane.NewRabbitFactory(connURL, laneTransportConfig(tl.consumer, dlxName, dlqName)),
				InitialDelay: 50 * time.Millisecond,
				MaxDelay:     200 * time.Millisecond,
				Logger:       discardLogger(),
			})
			require.NoError(t, sup.Start(ctx))
			defer func() { _ = sup.Shutdown(context.Background(), true) }()

			require.NoError(t, setupConn.GetChannel().PublishWithContext(ctx, "", qName, false, false, amqp.Publishing{
				ContentType: "application/json",
				Body:        []byte("{bad json"),
			}))

			require.Eventually(t, func() bool {
				dlqInfo, qErr := setupConn.GetChannel().QueueDeclarePassive(dlqName, false, false, false, false, nil)
				return qErr == nil && dlqInfo.Messages == 1
			}, 10*time.Second, 20*time.Millisecond)

			// A redelivery would arrive within this window: the handler must run once.
			time.Sleep(300 * time.Millisecond)
			require.NoError(t, sup.Shutdown(ctx, true))
			require.Equal(t, int32(1), calls.Load(), "the handler must run once: the transport never retries")

			qInfo, err := setupConn.GetChannel().QueueDeclarePassive(qName, false, false, false, false, nil)
			require.NoError(t, err)
			require.Equal(t, 0, qInfo.Messages, "the work queue must be empty")

			dlqMsg, ok, err := setupConn.GetChannel().Get(dlqName, true)
			require.NoError(t, err)
			require.True(t, ok, "expected 1 message in the dead-letter queue")
			require.Equal(t, "{bad json", string(dlqMsg.Body))
			require.Equal(t, rabbit.DeadReasonPermanent, strings.TrimSpace(fmt.Sprint(dlqMsg.Headers[rabbit.HeaderDeadReason])))
			require.Equal(t, int64(0), headerRetryCount(dlqMsg.Headers), "x-retry-count must be 0 or absent")
		})
	}
}

// TestLane_CancelledContextRequeues: a handler error that arrives with the lane's context
// cancelled (a shutdown) does not kill the message. It goes back to its queue and the
// dead-letter queue stays empty (debt 176).
func TestLane_CancelledContextRequeues(t *testing.T) {
	SkipIfIntegrationTestsDisabled(t)

	ctx := context.Background()
	connURL := startRabbitContainerURL(t, ctx)

	setupConn, err := rabbit.Connect(connURL)
	require.NoError(t, err)
	defer func() { _ = setupConn.Close() }()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	qName := "test_transport_cancel_q_" + suffix
	dlxName := "test_transport_cancel_dlx_" + suffix
	dlqName := "test_transport_cancel_dlq_" + suffix
	defer declareTestQueues(t, setupConn, qName, dlxName, dlqName)()

	laneCtx, cancelLane := context.WithCancel(ctx)
	defer cancelLane()

	var calls atomic.Int32
	handled := make(chan struct{})
	handler := func(hCtx context.Context, _ []byte) error {
		if calls.Add(1) == 1 {
			// The shutdown arrives while the message is being handled.
			cancelLane()
			<-hCtx.Done()
			close(handled)
		}
		return fmt.Errorf("interrupted by shutdown: %w", context.Canceled)
	}

	sup := lane.NewSupervisor(lane.SupervisorConfig{
		Lane:         "review",
		Queue:        qName,
		Handler:      handler,
		Factory:      lane.NewRabbitFactory(connURL, laneTransportConfig("edugo-worker", dlxName, dlqName)),
		InitialDelay: 50 * time.Millisecond,
		MaxDelay:     200 * time.Millisecond,
		Logger:       discardLogger(),
	})
	require.NoError(t, sup.Start(laneCtx))
	defer func() { _ = sup.Shutdown(context.Background(), true) }()

	require.NoError(t, setupConn.GetChannel().PublishWithContext(ctx, "", qName, false, false, amqp.Publishing{
		ContentType: "application/json",
		Body:        []byte(`{"event_type":"attempt.review_requested"}`),
	}))

	select {
	case <-handled:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the handler")
	}
	require.NoError(t, sup.Shutdown(ctx, true))

	require.Eventually(t, func() bool {
		qInfo, qErr := setupConn.GetChannel().QueueDeclarePassive(qName, false, false, false, false, nil)
		return qErr == nil && qInfo.Messages == 1
	}, 10*time.Second, 20*time.Millisecond, "the message must go back to its queue")

	dlqInfo, err := setupConn.GetChannel().QueueDeclarePassive(dlqName, false, false, false, false, nil)
	require.NoError(t, err)
	require.Equal(t, 0, dlqInfo.Messages, "a cancelled context must not dead-letter the message")
}
