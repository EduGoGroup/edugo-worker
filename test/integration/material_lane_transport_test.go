//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-shared/messaging/rabbit"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/bootstrap"
	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/messaging/lane"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

type staticTokenProvider string

func (t staticTokenProvider) Token() (string, error) {
	return string(t), nil
}

type stubSettingsReader struct {
	mode string
}

func (s stubSettingsReader) GetSettings(_ context.Context, schoolID string) (m2m.SchoolSettings, error) {
	return m2m.SchoolSettings{
		SchoolID: schoolID,
		Settings: []m2m.ResolvedSetting{
			{Key: schoolsettings.KeyPipelineMode, Value: s.mode, Source: "school"},
		},
	}, nil
}

type recordedParkCall struct {
	phase      int16
	waitingOn  string
	reasonCode string
}

func declareTestQueues(t *testing.T, conn *rabbit.Connection, qName, dlxName, dlqName string) func() {
	t.Helper()

	_, err := conn.DeclareQueue(rabbit.QueueConfig{
		Name:       qName,
		Durable:    false,
		AutoDelete: false,
	})
	require.NoError(t, err)

	ch := conn.GetChannel()
	require.NotNil(t, ch)

	require.NoError(t, ch.ExchangeDeclare(dlxName, "direct", true, false, false, false, nil))
	_, err = ch.QueueDeclare(dlqName, true, false, false, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(dlqName, dlqName, dlxName, false, nil))

	return func() {
		cleanupCh := conn.GetChannel()
		if cleanupCh != nil {
			_, _ = cleanupCh.QueueDelete(qName, false, false, false)
			_, _ = cleanupCh.QueueDelete(dlqName, false, false, false)
			_ = cleanupCh.ExchangeDelete(dlxName, false, false)
		}
	}
}

func newIntegrationMaterialRegistry(
	t *testing.T,
	learningURL string,
	ollamaURL string,
) *processor.Registry {
	t.Helper()

	log := discardLogger()
	eng, err := bootstrap.NewFlowEngine(policy.Default(), bootstrap.FlowSpecs(), log)
	require.NoError(t, err)

	store := m2m.NewLearningPipelineClient(m2m.LearningPipelineClientConfig{
		BaseURL:       learningURL,
		Timeout:       3 * time.Second,
		TokenProvider: staticTokenProvider("test-token"),
	})
	gen := ollama.New(ollama.Config{
		BaseURL: ollamaURL,
		Model:   "gemma4:e4b",
		Timeout: 2 * time.Second,
	})

	learningCause := m2m.NewTranslator()
	genCause := ollama.NewTranslator(nil, gen)

	// La configuración del troceo va escrita en el test: es la que tenía al escribirse
	// y la prueba es del transporte, no del tamaño de los trozos.
	chunkCfg := chunking.Config{TargetWords: 650, MaxWords: 800, MinWords: 500, MergeThresholdWords: 150}

	extractor, err := pdf.NewExtractor(log, 1024*1024)
	if err != nil {
		t.Fatalf("pdf.NewExtractor: %v", err)
	}
	matFlow := material.New(material.Config{
		Engine:            eng,
		Settings:          stubSettingsReader{mode: schoolsettings.PipelineModeOn},
		Store:             store,
		Extractor:         extractor,
		Download:          m2m.DownloadFile,
		Provider:          gen,
		ChunkConfig:       chunkCfg,
		DownloadMaxBytes:  1024 * 1024,
		HeartbeatInterval: 0,
		ParkTimeout:       3 * time.Second,
		SettingsCause:     learningCause,
		LearningCause:     learningCause,
		DownloadCause:     m2m.NewDownloadTranslator(),
		PDFCause:          pdf.NewTranslator(),
		GenerateCause:     genCause,
		Running:           material.NewRunning(),
		Logger:            log,
	})

	reg := processor.NewRegistry(log)
	reg.Register(matFlow)
	return reg
}

func headerRetryCount(headers amqp.Table) int64 {
	if headers == nil {
		return 0
	}
	switch v := headers[rabbit.HeaderRetryCount].(type) {
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	default:
		return 0
	}
}

func TestMaterialLane_ParkAcksWithoutRedelivery(t *testing.T) {
	SkipIfIntegrationTestsDisabled(t)

	ctx := context.Background()
	connURL := startRabbitContainerURL(t, ctx)

	setupConn, err := rabbit.Connect(connURL)
	require.NoError(t, err)
	defer func() { _ = setupConn.Close() }()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	t.Run("park_acks_without_redelivery", func(t *testing.T) {
		qName := "test_material_park_q_" + suffix
		dlxName := "test_material_park_dlx_" + suffix
		dlqName := "test_material_park_dlq_" + suffix

		cleanupQueues := declareTestQueues(t, setupConn, qName, dlxName, dlqName)
		defer cleanupQueues()

		var (
			mu           sync.Mutex
			takeJobCalls atomic.Int32
			parkCalls    []recordedParkCall
		)
		parkedCh := make(chan struct{}, 2)

		learningSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/pipeline/jobs/job-park-1":
				_ = json.NewEncoder(w).Encode(m2m.PipelineJob{
					JobID:       "job-park-1",
					MaterialID:  "mat-1",
					Status:      "pending",
					Phase:       0,
					ChunkCounts: map[string]int{"pending": 1},
				})
			case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/internal/pipeline/jobs/job-park-1/status":
				var body struct {
					Status     string  `json:"status"`
					Phase      int16   `json:"phase"`
					WaitingOn  *string `json:"waiting_on"`
					ReasonCode *string `json:"reason_code"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.WaitingOn != nil {
					rc := ""
					if body.ReasonCode != nil {
						rc = *body.ReasonCode
					}
					mu.Lock()
					parkCalls = append(parkCalls, recordedParkCall{
						phase:      body.Phase,
						waitingOn:  *body.WaitingOn,
						reasonCode: rc,
					})
					mu.Unlock()
					select {
					case parkedCh <- struct{}{}:
					default:
					}
				} else {
					takeJobCalls.Add(1)
				}
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/pipeline/jobs/job-park-1/chunks/pending":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"chunk": map[string]any{
						"chunk_id":   "chunk-1",
						"job_id":     "job-park-1",
						"seq":        0,
						"chunk_text": "Contenido de prueba para validar park.",
						"status":     "pending",
					},
					"prev_summary": nil,
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer learningSrv.Close()

		// Closed httptest server produces immediate connection refused -> CauseService.
		closedOllama := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedOllamaURL := closedOllama.URL
		closedOllama.Close()

		reg := newIntegrationMaterialRegistry(t, learningSrv.URL, closedOllamaURL)
		var processCalls atomic.Int32
		handler := func(hCtx context.Context, body []byte) error {
			processCalls.Add(1)
			return reg.Process(hCtx, body)
		}

		consumerCfg := bootstrap.WithTransportHooks(rabbit.ConsumerConfig{
			Name:          "test-material-park",
			AutoAck:       false,
			PrefetchCount: 1,
			DLQ: rabbit.DLQConfig{
				Enabled:       true,
				MaxRetries:    0,
				RetryDelay:    50 * time.Millisecond,
				DLXExchange:   dlxName,
				DLXRoutingKey: dlqName,
			},
		}, discardLogger())

		sup := lane.NewSupervisor(lane.SupervisorConfig{
			Lane:         "material",
			Queue:        qName,
			Handler:      handler,
			Factory:      lane.NewRabbitFactory(connURL, consumerCfg),
			InitialDelay: 50 * time.Millisecond,
			MaxDelay:     200 * time.Millisecond,
			Logger:       discardLogger(),
		})
		require.NoError(t, sup.Start(ctx))
		defer func() { _ = sup.Shutdown(context.Background(), true) }()

		payload, err := json.Marshal(events.MaterialAssessmentRequestedEvent{
			EventType: events.EventTypeMaterialAssessmentRequested,
			Payload: events.MaterialAssessmentRequestedPayload{
				JobID:      "job-park-1",
				MaterialID: "mat-1",
				SchoolID:   "school-1",
			},
		})
		require.NoError(t, err)

		pubCh := setupConn.GetChannel()
		require.NoError(t, pubCh.PublishWithContext(ctx, "", qName, false, false, amqp.Publishing{
			ContentType: "application/json",
			Body:        payload,
		}))

		select {
		case <-parkedCh:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for ParkJob call")
		}

		// Allow consumer ack to complete before checking queue counts.
		require.Eventually(t, func() bool {
			qInfo, qErr := setupConn.GetChannel().QueueDeclarePassive(qName, false, false, false, false, nil)
			return qErr == nil && qInfo.Messages == 0
		}, 5*time.Second, 20*time.Millisecond)

		require.NoError(t, sup.Shutdown(ctx, true))

		require.Equal(t, int32(1), processCalls.Load(), "handler must run once without redelivery")
		require.Equal(t, int32(1), takeJobCalls.Load(), "take_job must run once without redelivery")

		qInfo, err := setupConn.GetChannel().QueueDeclarePassive(qName, false, false, false, false, nil)
		require.NoError(t, err)
		require.Equal(t, 0, qInfo.Messages, "work queue must be empty after park ACK")

		dlqInfo, err := setupConn.GetChannel().QueueDeclarePassive(dlqName, false, false, false, false, nil)
		require.NoError(t, err)
		require.Equal(t, 0, dlqInfo.Messages, "DLQ must be empty after park ACK")

		mu.Lock()
		gotParks := append([]recordedParkCall(nil), parkCalls...)
		mu.Unlock()
		require.Len(t, gotParks, 1)
		require.Equal(t, m2m.WaitingOnService, gotParks[0].waitingOn)
		require.Equal(t, string(material.StepDigestChunk)+"_service", gotParks[0].reasonCode)
	})

	t.Run("malformed_dead_letters_immediately", func(t *testing.T) {
		qName := "test_material_malformed_q_" + suffix
		dlxName := "test_material_malformed_dlx_" + suffix
		dlqName := "test_material_malformed_dlq_" + suffix

		cleanupQueues := declareTestQueues(t, setupConn, qName, dlxName, dlqName)
		defer cleanupQueues()

		learningSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer learningSrv.Close()

		closedOllama := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedOllamaURL := closedOllama.URL
		closedOllama.Close()

		reg := newIntegrationMaterialRegistry(t, learningSrv.URL, closedOllamaURL)
		var processCalls atomic.Int32
		handler := func(hCtx context.Context, body []byte) error {
			processCalls.Add(1)
			return reg.Process(hCtx, body)
		}

		consumerCfg := bootstrap.WithTransportHooks(rabbit.ConsumerConfig{
			Name:          "test-material-malformed",
			AutoAck:       false,
			PrefetchCount: 1,
			DLQ: rabbit.DLQConfig{
				Enabled:       true,
				MaxRetries:    0,
				RetryDelay:    50 * time.Millisecond,
				DLXExchange:   dlxName,
				DLXRoutingKey: dlqName,
			},
		}, discardLogger())

		sup := lane.NewSupervisor(lane.SupervisorConfig{
			Lane:         "material",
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
		require.NoError(t, pubCh.PublishWithContext(ctx, "", qName, false, false, amqp.Publishing{
			ContentType: "application/json",
			Body:        []byte("{bad json"),
		}))

		require.Eventually(t, func() bool {
			dlqInfo, qErr := setupConn.GetChannel().QueueDeclarePassive(dlqName, false, false, false, false, nil)
			return qErr == nil && dlqInfo.Messages == 1
		}, 10*time.Second, 20*time.Millisecond)

		require.NoError(t, sup.Shutdown(ctx, true))
		require.Equal(t, int32(1), processCalls.Load(), "malformed message must not be retried")

		dlqMsg, ok, err := setupConn.GetChannel().Get(dlqName, true)
		require.NoError(t, err)
		require.True(t, ok, "expected 1 message in DLQ")
		require.Equal(t, "{bad json", string(dlqMsg.Body))
		require.Equal(t, rabbit.DeadReasonPermanent, strings.TrimSpace(fmt.Sprint(dlqMsg.Headers[rabbit.HeaderDeadReason])))
		require.Equal(t, int64(0), headerRetryCount(dlqMsg.Headers), "x-retry-count must be 0 or absent")
	})
}
