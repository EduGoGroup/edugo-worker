package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
)

type recordedOllamaCall struct {
	Path    string
	Model   string
	IsJudge bool
}

type fakeMaterialAPIServer struct {
	mu           sync.Mutex
	settingsHits int
	getJobHits   int
	deliverHits  int
	job          m2m.PipelineJob
	chunks       []*m2m.NextChunk
	chunkIdx     int
	candidates   []m2m.CandidateRecord
}

func newFakeMaterialAPIServer(t *testing.T, job m2m.PipelineJob, chunks []*m2m.NextChunk) (*fakeMaterialAPIServer, *httptest.Server) {
	t.Helper()
	st := &fakeMaterialAPIServer{
		job:    job,
		chunks: chunks,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path

		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/internal/schools/") && strings.HasSuffix(p, "/settings"):
			st.mu.Lock()
			st.settingsHits++
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(m2m.SchoolSettings{
				SchoolID: "school-1",
				Settings: []m2m.ResolvedSetting{{Key: "llm.pipeline.mode", Value: "on", Source: "school"}},
			})

		case r.Method == http.MethodGet && p == "/api/v1/internal/pipeline/jobs/job-1":
			st.mu.Lock()
			st.getJobHits++
			cp := st.job
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)

		case r.Method == http.MethodPatch && p == "/api/v1/internal/pipeline/jobs/job-1/status":
			var body struct {
				Status string `json:"status"`
				Phase  int16  `json:"phase"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			st.mu.Lock()
			if body.Status != "" {
				st.job.Status = body.Status
			}
			if body.Phase > st.job.Phase {
				st.job.Phase = body.Phase
			}
			st.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))

		case r.Method == http.MethodGet && p == "/api/v1/internal/pipeline/jobs/job-1/chunks/pending":
			st.mu.Lock()
			var ch *m2m.NextChunk
			if st.chunkIdx < len(st.chunks) {
				ch = st.chunks[st.chunkIdx]
				st.chunkIdx++
			}
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"chunk": ch, "prev_summary": nil})

		case r.Method == http.MethodPut && strings.HasSuffix(p, "/artifacts"):
			var req struct {
				Candidates []m2m.CandidatePayload `json:"candidates"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			st.mu.Lock()
			for i, c := range req.Candidates {
				status := c.Status
				if status == "" {
					status = "candidate"
				}
				st.candidates = append(st.candidates, m2m.CandidateRecord{
					ID:            "cand-" + string(rune('a'+len(st.candidates)+i)),
					ChunkID:       "ch-1",
					ChunkSequence: 0,
					Payload:       c.Payload,
					Status:        status,
				})
			}
			st.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))

		case r.Method == http.MethodGet && p == "/api/v1/internal/pipeline/jobs/job-1/candidates":
			st.mu.Lock()
			out := append([]m2m.CandidateRecord(nil), st.candidates...)
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"candidates": out})

		case r.Method == http.MethodPatch && p == "/api/v1/internal/pipeline/candidates":
			var req struct {
				Updates []m2m.CandidateUpdate `json:"updates"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			st.mu.Lock()
			for _, u := range req.Updates {
				for i := range st.candidates {
					if st.candidates[i].ID != u.ID {
						continue
					}
					if u.Status != nil {
						st.candidates[i].Status = *u.Status
					}
					if u.DedupeGroup != nil {
						st.candidates[i].DedupeGroup = u.DedupeGroup
					}
					if u.Score != nil {
						v := *u.Score
						st.candidates[i].Score = &v
					}
					if len(u.Embedding) > 0 {
						st.candidates[i].Embedding = u.Embedding
					}
				}
			}
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"updated": len(req.Updates)})

		case r.Method == http.MethodGet && p == "/api/v1/internal/pipeline/jobs/job-1/ideas":
			_ = json.NewEncoder(w).Encode(map[string]any{"main_ideas": []string{"fracciones equivalentes"}})

		case r.Method == http.MethodPost && p == "/api/v1/internal/pipeline/jobs/job-1/deliver":
			st.mu.Lock()
			st.deliverHits++
			st.job.Status = "done"
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"assessment_id": "assess-1", "questions": 2})

		default:
			t.Errorf("unexpected HTTP request: %s %s", r.Method, p)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return st, srv
}

func materialEventPayload(t *testing.T, jobID, materialID, schoolID string) []byte {
	t.Helper()
	raw, err := json.Marshal(events.MaterialAssessmentRequestedEvent{
		EventType: events.EventTypeMaterialAssessmentRequested,
		Payload: events.MaterialAssessmentRequestedPayload{
			JobID:      jobID,
			MaterialID: materialID,
			SchoolID:   schoolID,
		},
	})
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	return raw
}

func TestMaterialFlowRegistered(t *testing.T) {
	t.Parallel()

	apiState, apiSrv := newFakeMaterialAPIServer(t, m2m.PipelineJob{
		JobID:      "job-1",
		MaterialID: "mat-1",
		Status:     "done",
		Phase:      2,
	}, nil)
	defer apiSrv.Close()

	ollamaSrv := newSimpleOllamaServer(t, nil, nil)
	pol, src := loadOverlayPolicy(t, `{
  "version": 1,
  "environment": "local",
  "hosts": { "local": { "warmup": null, "probe": { "enabled": false } } }
}`)

	cfg := &config.Config{
		Logging:     config.LoggingConfig{Level: "info"},
		APIAcademic: config.APIAcademicConfig{BaseURL: apiSrv.URL, Timeout: 5 * time.Second},
		APILearning: config.APILearningConfig{BaseURL: apiSrv.URL, Timeout: 5 * time.Second},
		ServiceJWT:  config.ServiceJWTConfig{Secret: "test-secret", Issuer: "worker", Audience: "edugo-api-academic"},
		LLM:         config.LLMConfig{Hosts: map[string]config.LLMHostConfig{"local": {BaseURL: ollamaSrv.URL}}},
	}

	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = &lineLogger{}
	res, cleanup, err := b.
		WithPolicy(pol, src).
		WithM2MClients().
		WithInfrastructure().
		WithExecutors().
		WithProcessors().
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer func() { _ = cleanup() }()

	if !slices.Contains(res.ProcessorRegistry.RegisteredTypes(), events.EventTypeMaterialAssessmentRequested) {
		t.Fatalf("expected %q in RegisteredTypes(), got %v",
			events.EventTypeMaterialAssessmentRequested, res.ProcessorRegistry.RegisteredTypes())
	}

	if err := res.ProcessorRegistry.Process(context.Background(), materialEventPayload(t, "job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process valid done job: %v", err)
	}
	apiState.mu.Lock()
	settingsHits, getJobHits := apiState.settingsHits, apiState.getJobHits
	apiState.mu.Unlock()
	if settingsHits != 1 || getJobHits != 1 {
		t.Fatalf("expected registered material flow to run (settings=%d getJob=%d)", settingsHits, getJobHits)
	}

	if err := res.ProcessorRegistry.Process(context.Background(), materialEventPayload(t, "", "mat-1", "school-1")); !errors.Is(err, material.ErrMalformedEvent) {
		t.Fatalf("expected ErrMalformedEvent from dispatched flow, got: %v", err)
	}
}

func TestMaterialFlow_UsesItsLaneExecutors(t *testing.T) {
	t.Parallel()

	apiState, apiSrv := newFakeMaterialAPIServer(
		t,
		m2m.PipelineJob{
			JobID:       "job-1",
			MaterialID:  "mat-1",
			Status:      "pending",
			Phase:       0,
			ChunkCounts: map[string]int{"pending": 1},
		},
		[]*m2m.NextChunk{{
			ChunkID:   "ch-1",
			JobID:     "job-1",
			Seq:       0,
			ChunkText: "Las fracciones equivalentes representan la misma parte de la unidad.",
			Status:    "pending",
		}},
	)
	defer apiSrv.Close()

	var mu sync.Mutex
	var calls []recordedOllamaCall
	var proposeCalls atomic.Int32

	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
		}
		_ = json.Unmarshal(raw, &req)

		isJudge := strings.Contains(req.Prompt, "Comparas UN elemento esperado")
		mu.Lock()
		calls = append(calls, recordedOllamaCall{Path: r.URL.Path, Model: req.Model, IsJudge: isJudge})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/embed" {
			// Cosine similarity = 4/5 = 0.80, inside the gray zone [0.50, 0.93) to force judge_pair.
			_, _ = w.Write([]byte(`{"embeddings":[[1,0,0,0],[4,3,0,0]]}`))
			return
		}
		if req.Prompt == "" {
			_, _ = w.Write([]byte(`{"model":"` + req.Model + `","response":"","done":true,"done_reason":"load"}`))
			return
		}

		var respJSON string
		switch {
		case isJudge:
			respJSON = `{"verdict":"incorrect","score":0.0,"feedback":"preguntas distintas"}`
		case strings.Contains(req.Prompt, "CLASIFICAS qué tan relacionada"):
			respJSON = `{"category":"central","rationale":"ok"}`
		case strings.HasPrefix(req.Prompt, "Eres un verificador de preguntas"):
			respJSON = `{"verdict":"supported"}`
		case strings.HasPrefix(req.Prompt, "Eres un generador de preguntas"):
			idx := proposeCalls.Add(1)
			switch {
			case strings.Contains(req.Prompt, `"question_type" es SIEMPRE "short_answer"`):
				respJSON = `{"candidates":[{"version":1,"question_type":"short_answer","question_text":"¿Qué representan las fracciones equivalentes?","correct_answer":"la misma parte","source_ideas":["fracciones equivalentes"]}]}`
			case strings.Contains(req.Prompt, `"question_type" es SIEMPRE "open_ended"`):
				respJSON = `{"candidates":[{"version":1,"question_type":"open_ended","question_text":"Explica cómo reconocer dos fracciones equivalentes.","source_ideas":["fracciones equivalentes"]}]}`
			default:
				_ = idx
				respJSON = `{"candidates":[]}`
			}
		default:
			respJSON = `{"version":1,"chunk_topic":"fracciones","summary":"Resumen sobre fracciones equivalentes.","main_ideas":["fracciones equivalentes"],"secondary_ideas":[]}`
		}
		out, _ := json.Marshal(map[string]any{"response": respJSON, "done": true, "done_reason": "stop"})
		_, _ = w.Write(out)
	}))
	defer ollamaSrv.Close()

	pol, src := loadOverlayPolicy(t, `{
  "version": 1,
  "environment": "local",
  "calibrated_by": {
    "executors.gen_pdf.output_cap_tokens": "test-run"
  },
  "hosts": {
    "local": {
      "warmup": null,
      "probe": { "enabled": false }
    }
  },
  "executors": {
    "gen_pdf": {
      "host": "local",
      "class": "generate",
      "model": "gemma4:e2b",
      "output_cap_tokens": {
        "review_answer": null, "judge_pair": null, "check_criterion": null,
        "extract_ideas": null, "score_relevance": null, "digest_summary": null, "digest_ideas": null,
        "propose_multiple_choice": null, "propose_multiple_select": null, "propose_true_false": null,
        "propose_short_answer": null, "propose_open_ended": null, "verify_candidate": null,
        "prepare_question": null, "generate_assessment": null
      }
    },
    "embed_mat": {
      "host": "local",
      "class": "embed",
      "model": "nomic-embed"
    }
  },
  "flows": {
    "review": { "executors": { "generate": "gen_main" } },
    "material": { "executors": { "generate": "gen_pdf", "embed": "embed_mat" } }
  }
}`)

	cfg := &config.Config{
		Logging:     config.LoggingConfig{Level: "info"},
		APIAcademic: config.APIAcademicConfig{BaseURL: apiSrv.URL, Timeout: 5 * time.Second},
		APILearning: config.APILearningConfig{BaseURL: apiSrv.URL, Timeout: 5 * time.Second},
		ServiceJWT:  config.ServiceJWTConfig{Secret: "test-secret", Issuer: "worker", Audience: "edugo-api-academic"},
		LLM:         config.LLMConfig{Hosts: map[string]config.LLMHostConfig{"local": {BaseURL: ollamaSrv.URL}}},
	}

	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = &lineLogger{}
	res, cleanup, err := b.
		WithPolicy(pol, src).
		WithM2MClients().
		WithInfrastructure().
		WithExecutors().
		WithProcessors().
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer func() { _ = cleanup() }()

	if err := res.ProcessorRegistry.Process(context.Background(), materialEventPayload(t, "job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process material flow: %v", err)
	}

	apiState.mu.Lock()
	deliverHits := apiState.deliverHits
	apiState.mu.Unlock()
	if deliverHits != 1 {
		t.Fatalf("expected 1 deliver call, got %d", deliverHits)
	}

	mu.Lock()
	recorded := append([]recordedOllamaCall(nil), calls...)
	mu.Unlock()

	var genCount, embedCount, judgeCount int
	for _, c := range recorded {
		switch c.Path {
		case "/api/generate":
			genCount++
			if c.Model != "gemma4:e2b" {
				t.Errorf("generate request used model %q, want %q", c.Model, "gemma4:e2b")
			}
			if c.IsJudge {
				judgeCount++
				if c.Model != "gemma4:e2b" {
					t.Errorf("judge_pair request used model %q, want material lane model %q", c.Model, "gemma4:e2b")
				}
			}
		case "/api/embed":
			embedCount++
			if c.Model != "nomic-embed" {
				t.Errorf("embed request used model %q, want %q", c.Model, "nomic-embed")
			}
		}
	}
	if genCount == 0 {
		t.Fatal("expected at least one /api/generate request from material flow")
	}
	if judgeCount == 0 {
		t.Fatal("expected at least one judge_pair request from material flow gray-zone embeddings")
	}
	if embedCount == 0 {
		t.Fatal("expected at least one /api/embed request from material flow")
	}
}
