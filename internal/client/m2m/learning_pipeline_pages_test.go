package m2m

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func getJobFromBody(t *testing.T, body string) *PipelineJob {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
	job, err := c.GetJob(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("GetJob falló: %v", err)
	}
	return job
}

func TestLearningPipelineClient_GetJob_PageRange(t *testing.T) {
	t.Run("con rango", func(t *testing.T) {
		job := getJobFromBody(t, `{"job_id":"job-1","status":"pending","page_from":10,"page_to":50}`)
		if job.PageFrom == nil || *job.PageFrom != 10 || job.PageTo == nil || *job.PageTo != 50 {
			t.Fatalf("rango mal mapeado: from=%v to=%v", job.PageFrom, job.PageTo)
		}
	})

	t.Run("medio rango", func(t *testing.T) {
		job := getJobFromBody(t, `{"job_id":"job-1","status":"pending","page_from":3,"page_to":null}`)
		if job.PageFrom == nil || *job.PageFrom != 3 || job.PageTo != nil {
			t.Fatalf("medio rango mal mapeado: from=%v to=%v", job.PageFrom, job.PageTo)
		}
		job = getJobFromBody(t, `{"job_id":"job-1","status":"pending","page_to":2}`)
		if job.PageFrom != nil || job.PageTo == nil || *job.PageTo != 2 {
			t.Fatalf("solo page_to mal mapeado: from=%v to=%v", job.PageFrom, job.PageTo)
		}
	})

	t.Run("en null es el documento entero", func(t *testing.T) {
		job := getJobFromBody(t, `{"job_id":"job-1","status":"pending","page_from":null,"page_to":null}`)
		if job.PageFrom != nil || job.PageTo != nil {
			t.Fatalf("null debe dejar el rango vacío: from=%v to=%v", job.PageFrom, job.PageTo)
		}
	})

	t.Run("sin las claves es el documento entero", func(t *testing.T) {
		job := getJobFromBody(t, `{"job_id":"job-1","status":"pending"}`)
		if job.PageFrom != nil || job.PageTo != nil {
			t.Fatalf("sin claves debe dejar el rango vacío: from=%v to=%v", job.PageFrom, job.PageTo)
		}
	})
}

func TestLearningPipelineClient_SaveChunks_SendsPages(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/pipeline/jobs/job-1/chunks" {
			t.Errorf("petición inesperada: %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Chunks []map[string]any `json:"chunks"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("cuerpo ilegible: %v", err)
		}
		got = body.Chunks
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	c := NewLearningPipelineClient(LearningPipelineClientConfig{BaseURL: srv.URL, TokenProvider: staticToken{"tok"}})
	err := c.SaveChunks(context.Background(), "job-1", []ChunkInput{
		{Seq: 0, ChunkText: "uno", PageFrom: 3, PageTo: 4},
		{Seq: 1, ChunkText: "dos", PageFrom: 4, PageTo: 4},
	})
	if err != nil {
		t.Fatalf("SaveChunks falló: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("trozos enviados = %d, quiero 2", len(got))
	}
	want := []map[string]any{
		{"seq": float64(0), "chunk_text": "uno", "page_from": float64(3), "page_to": float64(4)},
		{"seq": float64(1), "chunk_text": "dos", "page_from": float64(4), "page_to": float64(4)},
	}
	for i := range want {
		if len(got[i]) != len(want[i]) {
			t.Fatalf("trozo %d: claves %v, quiero %v", i, got[i], want[i])
		}
		for k, v := range want[i] {
			if got[i][k] != v {
				t.Fatalf("trozo %d: %s = %v, quiero %v", i, k, got[i][k], v)
			}
		}
	}
}

func TestChunkInput_WithoutPagesOmitsThem(t *testing.T) {
	raw, err := json.Marshal(ChunkInput{Seq: 2, ChunkText: "tres"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(raw) != `{"seq":2,"chunk_text":"tres"}` {
		t.Fatalf("sin páginas no deben viajar las claves: %s", raw)
	}
}
