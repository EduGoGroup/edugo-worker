package m2m

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decodeBodyMap(t *testing.T, r *http.Request) (map[string]any, string) {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("leyendo body: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decodificando body %q: %v", string(raw), err)
	}
	return m, string(raw)
}

func TestLearningPipelineClient_ParkJob_OK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("método inesperado: %s", r.Method)
		}
		if r.URL.Path != "/api/v1/internal/pipeline/jobs/job-42/status" {
			t.Errorf("path inesperado: %s", r.URL.Path)
		}
		m, raw := decodeBodyMap(t, r)
		if m["status"] != "processing" {
			t.Errorf("status = %v, esperaba processing (raw=%s)", m["status"], raw)
		}
		if m["phase"] != float64(1) {
			t.Errorf("phase = %v, esperaba 1", m["phase"])
		}
		if m["waiting_on"] != WaitingOnService {
			t.Errorf("waiting_on = %v, esperaba %q", m["waiting_on"], WaitingOnService)
		}
		if m["reason_code"] != "provider_rate_limited" {
			t.Errorf("reason_code = %v, esperaba provider_rate_limited", m["reason_code"])
		}
		if _, exists := m["last_error"]; exists {
			t.Errorf("last_error no debía enviarse en ParkJob: %s", raw)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
	if err := c.ParkJob(context.Background(), "job-42", 1, "provider_rate_limited"); err != nil {
		t.Fatalf("ParkJob falló: %v", err)
	}
}

func TestLearningPipelineClient_ParkJob_ValidationAnd409(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()

	c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
	if err := c.ParkJob(context.Background(), "", 1, "provider_down"); err == nil {
		t.Fatal("esperaba error con job_id vacío")
	}
	if err := c.ParkJob(context.Background(), "job-1", 1, ""); err == nil {
		t.Fatal("esperaba error con reason_code vacío")
	}
	if called {
		t.Fatal("validación local no debía llamar a la red")
	}

	err := c.ParkJob(context.Background(), "job-1", 1, "provider_down")
	if !errors.Is(err, ErrPipelineConflict) {
		t.Fatalf("esperaba ErrPipelineConflict, got: %v", err)
	}
}

func TestLearningPipelineClient_FailJob_JSONAndEmptyOmission(t *testing.T) {
	cases := []struct {
		name           string
		lastError      string
		reasonCode     *string
		wantLastError  bool
		wantReasonCode bool
	}{
		{
			name:           "con lastError y reasonCode",
			lastError:      "llm agotado",
			reasonCode:     strPtr("llm_unavailable"),
			wantLastError:  true,
			wantReasonCode: true,
		},
		{
			name:           "reasonCode vacío se omite",
			lastError:      "fallo terminal",
			reasonCode:     strPtr(""),
			wantLastError:  true,
			wantReasonCode: false,
		},
		{
			name:           "lastError vacío y reasonCode nil se omiten",
			lastError:      "",
			reasonCode:     nil,
			wantLastError:  false,
			wantReasonCode: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch {
					t.Errorf("método inesperado: %s", r.Method)
				}
				if r.URL.Path != "/api/v1/internal/pipeline/jobs/job-9/status" {
					t.Errorf("path inesperado: %s", r.URL.Path)
				}
				m, raw := decodeBodyMap(t, r)
				if m["status"] != "failed" || m["phase"] != float64(2) {
					t.Errorf("status/phase inesperados: %s", raw)
				}
				if _, exists := m["waiting_on"]; exists {
					t.Errorf("waiting_on no debía enviarse en FailJob: %s", raw)
				}
				if _, exists := m["last_error"]; exists != tc.wantLastError {
					t.Errorf("last_error presencia=%v, esperaba %v (raw=%s)", exists, tc.wantLastError, raw)
				}
				if _, exists := m["reason_code"]; exists != tc.wantReasonCode {
					t.Errorf("reason_code presencia=%v, esperaba %v (raw=%s)", exists, tc.wantReasonCode, raw)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
			if err := c.FailJob(context.Background(), "job-9", 2, tc.lastError, tc.reasonCode); err != nil {
				t.Fatalf("FailJob falló: %v", err)
			}
		})
	}
}

func TestLearningPipelineClient_FailJob_EmptyJobIDAnd409(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()

	c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
	if err := c.FailJob(context.Background(), "", 0, "err", nil); err == nil {
		t.Fatal("esperaba error con job_id vacío")
	}
	if called {
		t.Fatal("job_id vacío no debía llamar a la red")
	}

	if err := c.FailJob(context.Background(), "job-9", 2, "err", strPtr("bad")); !errors.Is(err, ErrPipelineConflict) {
		t.Fatalf("esperaba ErrPipelineConflict, got: %v", err)
	}
}

func TestLearningPipelineClient_DeliverJob_OutcomeAndEmptyOmission(t *testing.T) {
	cases := []struct {
		name           string
		outcome        *string
		reasonCode     *string
		wantOutcome    string
		wantReasonCode string
	}{
		{
			name:    "nil nil envia json vacio",
			outcome: nil, reasonCode: nil,
		},
		{
			name:    "cadenas vacias se omiten",
			outcome: strPtr(""), reasonCode: strPtr(""),
		},
		{
			name:           "degraded con reason_code",
			outcome:        strPtr(JobOutcomeDegraded),
			reasonCode:     strPtr("partial_chunk_failure"),
			wantOutcome:    JobOutcomeDegraded,
			wantReasonCode: "partial_chunk_failure",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				m, raw := decodeBodyMap(t, r)
				if tc.wantOutcome == "" {
					if _, exists := m["outcome"]; exists {
						t.Errorf("outcome no debía serializarse: %s", raw)
					}
				} else if m["outcome"] != tc.wantOutcome {
					t.Errorf("outcome = %v, esperaba %q", m["outcome"], tc.wantOutcome)
				}
				if tc.wantReasonCode == "" {
					if _, exists := m["reason_code"]; exists {
						t.Errorf("reason_code no debía serializarse: %s", raw)
					}
				} else if m["reason_code"] != tc.wantReasonCode {
					t.Errorf("reason_code = %v, esperaba %q", m["reason_code"], tc.wantReasonCode)
				}
				_ = json.NewEncoder(w).Encode(deliverResponse{AssessmentID: "a-1", Questions: 5})
			}))
			defer srv.Close()

			c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
			id, q, err := c.DeliverJob(context.Background(), "job-1", tc.outcome, tc.reasonCode)
			if err != nil {
				t.Fatalf("DeliverJob falló: %v", err)
			}
			if id != "a-1" || q != 5 {
				t.Fatalf("respuesta inesperada: id=%q q=%d", id, q)
			}
		})
	}
}

func TestLearningPipelineClient_DeliverJob_409ConflictAnd422NoSelected(t *testing.T) {
	t.Run("409 conflict", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
		_, _, err := c.DeliverJob(context.Background(), "job-1", strPtr(JobOutcomeDegraded), strPtr("partial_chunk_failure"))
		if !errors.Is(err, ErrPipelineConflict) {
			t.Fatalf("esperaba ErrPipelineConflict, got: %v", err)
		}
	})

	t.Run("422 no selected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"code":"PIPELINE_NO_SELECTED_CANDIDATES"}`))
		}))
		defer srv.Close()

		c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
		_, _, err := c.DeliverJob(context.Background(), "job-1", strPtr(JobOutcomeDegraded), strPtr("no_candidates"))
		if !errors.Is(err, ErrNoSelectedCandidates) {
			t.Fatalf("esperaba ErrNoSelectedCandidates, got: %v", err)
		}
	})
}

func TestLearningPipelineClient_SaveChunkArtifacts_WireInvariants(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m, raw := decodeBodyMap(t, r)
		if m["reason_code"] != "chunk_degraded" {
			t.Errorf("reason_code = %v, esperaba chunk_degraded (raw=%s)", m["reason_code"], raw)
		}
		if strings.Contains(raw, `"status":"candidate"`) {
			t.Errorf("nunca se debe serializar status:candidate en el wire: %s", raw)
		}
		cands, ok := m["candidates"].([]any)
		if !ok || len(cands) != 3 {
			t.Fatalf("esperaba 3 candidatos, got %T (%s)", m["candidates"], raw)
		}
		c0 := cands[0].(map[string]any)
		if _, hasStatus := c0["status"]; hasStatus {
			t.Errorf("candidato normal no debía llevar status: %v", c0)
		}
		if _, hasReason := c0["reason_code"]; hasReason {
			t.Errorf("reason_code vacío en candidato debía omitirse: %v", c0)
		}
		c1 := cands[1].(map[string]any)
		if _, hasStatus := c1["status"]; hasStatus {
			t.Errorf("status='candidate' debía suprimirse: %v", c1)
		}
		c2 := cands[2].(map[string]any)
		if c2["status"] != "dropped_irrelevant" || c2["reason_code"] != "off_topic" {
			t.Errorf("dropped_irrelevant mal serializado: %v", c2)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
	err := c.SaveChunkArtifacts(
		context.Background(),
		"ch-1",
		strPtr("resumen"),
		json.RawMessage(`{"k":"v"}`),
		strPtr("chunk_degraded"),
		[]CandidatePayload{
			{Payload: json.RawMessage(`{"q":1}`), ReasonCode: strPtr("")},
			{Payload: json.RawMessage(`{"q":2}`), Status: "candidate"},
			{Payload: json.RawMessage(`{"q":3}`), Status: "dropped_irrelevant", ReasonCode: strPtr("off_topic")},
		},
	)
	if err != nil {
		t.Fatalf("SaveChunkArtifacts falló: %v", err)
	}
}

func TestLearningPipelineClient_SaveChunkArtifacts_EmptyReasonCodeOmitted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m, raw := decodeBodyMap(t, r)
		if _, exists := m["reason_code"]; exists {
			t.Errorf("reason_code vacío debía omitirse del JSON: %s", raw)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
	if err := c.SaveChunkArtifacts(context.Background(), "ch-1", nil, json.RawMessage(`{}`), strPtr(""), nil); err != nil {
		t.Fatalf("SaveChunkArtifacts falló: %v", err)
	}
}

func TestLearningPipelineClient_MarkChunkFailed_ReasonCodeAnd409(t *testing.T) {
	t.Run("con reason_code", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut || r.URL.Path != "/api/v1/internal/pipeline/chunks/ch-7/status" {
				t.Errorf("request inesperada: %s %s", r.Method, r.URL.Path)
			}
			m, raw := decodeBodyMap(t, r)
			if m["status"] != "failed" || m["reason"] != "invalid json" || m["reason_code"] != "llm_invalid_output" {
				t.Errorf("payload inesperado: %s", raw)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
		if err := c.MarkChunkFailed(context.Background(), "ch-7", "invalid json", strPtr("llm_invalid_output")); err != nil {
			t.Fatalf("MarkChunkFailed falló: %v", err)
		}
	})

	t.Run("reason_code vacio omitido", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m, raw := decodeBodyMap(t, r)
			if _, exists := m["reason_code"]; exists {
				t.Errorf("reason_code vacío debía omitirse: %s", raw)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
		if err := c.MarkChunkFailed(context.Background(), "ch-7", "bad", strPtr("")); err != nil {
			t.Fatalf("MarkChunkFailed falló: %v", err)
		}
	})

	t.Run("409 conflict", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
		if err := c.MarkChunkFailed(context.Background(), "ch-7", "bad", nil); !errors.Is(err, ErrPipelineConflict) {
			t.Fatalf("esperaba ErrPipelineConflict, got: %v", err)
		}
	})
}

func TestLearningPipelineClient_GetJob_StateFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"job_id":"job-1",
			"material_id":"mat-1",
			"material_title":"Física",
			"status":"processing",
			"phase":1,
			"outcome":"degraded",
			"waiting_on":"service",
			"reason_code":"provider_rate_limited",
			"resume_count":2,
			"next_resume_at":"2026-12-09T16:05:00Z",
			"chunk_counts":{"pending":1},
			"created_at":"2026-12-09T15:00:00Z",
			"updated_at":"2026-12-09T15:55:00Z"
		}`))
	}))
	defer srv.Close()

	c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
	got, err := c.GetJob(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("GetJob falló: %v", err)
	}
	if got.Outcome == nil || *got.Outcome != JobOutcomeDegraded {
		t.Fatalf("Outcome = %v, esperaba %q", got.Outcome, JobOutcomeDegraded)
	}
	if got.WaitingOn == nil || *got.WaitingOn != WaitingOnService {
		t.Fatalf("WaitingOn = %v, esperaba %q", got.WaitingOn, WaitingOnService)
	}
	if got.ReasonCode == nil || *got.ReasonCode != "provider_rate_limited" {
		t.Fatalf("ReasonCode = %v, esperaba provider_rate_limited", got.ReasonCode)
	}
	if got.ResumeCount != 2 {
		t.Fatalf("ResumeCount = %d, esperaba 2", got.ResumeCount)
	}
	if got.NextResumeAt == nil || *got.NextResumeAt != "2026-12-09T16:05:00Z" {
		t.Fatalf("NextResumeAt = %v", got.NextResumeAt)
	}
}
