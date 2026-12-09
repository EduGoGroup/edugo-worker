package material

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

type goldenReq struct {
	Name        string `json:"name"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	Body        string `json:"body"`
}

func readGoldenRequests(t *testing.T) map[string][]goldenReq {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "llm", "ollama", "testdata", "request_bytes.golden.json"))
	if err != nil {
		t.Fatalf("leyendo golden: %v", err)
	}
	var list []goldenReq
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("parseando golden: %v", err)
	}
	byName := make(map[string][]goldenReq)
	for _, g := range list {
		byName[g.Name] = append(byName[g.Name], g)
	}
	return byName
}

type rawHTTPRecorder struct {
	mu       sync.Mutex
	captured []goldenReq
	respond  func(path string, callIdx int, prompt string) (status int, body string)
}

func (rec *rawHTTPRecorder) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("leyendo body: %v", err)
		}
		var parsed struct {
			Prompt string `json:"prompt"`
		}
		_ = json.Unmarshal(raw, &parsed)

		rec.mu.Lock()
		idx := len(rec.captured)
		rec.captured = append(rec.captured, goldenReq{
			Method:      r.Method,
			Path:        r.URL.Path,
			ContentType: r.Header.Get("Content-Type"),
			Body:        string(raw),
		})
		rec.mu.Unlock()

		status, body := rec.respond(r.URL.Path, idx, parsed.Prompt)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func newGoldenFlow(t *testing.T, srvURL string, h *testHarness) *Flow {
	t.Helper()
	gen, ok := policy.Default().Assigned("material", policy.ClassGenerate)
	if !ok {
		t.Fatal("policy sin executor generate para material")
	}
	prov := ollama.New(ollama.Config{
		BaseURL: srvURL, Model: "golden-model", Temperature: 0, KeepAlive: 0, OutputCaps: gen.OutputCaps,
	})
	emb := ollama.NewEmbedder(ollama.EmbedConfig{
		BaseURL: srvURL, Model: "golden-embed", KeepAlive: 0,
	})
	tr := ollama.NewTranslator(func(context.Context) error { return nil }, nil)
	eng := h.engine
	cfg := Config{
		Engine: eng, Settings: h.settings, Store: h.store, Extractor: h.extract, Download: h.dl.fnCall,
		Provider: prov, ChunkConfig: h.flow.cfg.ChunkConfig, DownloadMaxBytes: 10 * 1024 * 1024,
		SettingsCause: m2m.NewTranslator(), LearningCause: m2m.NewTranslator(),
		DownloadCause: m2m.NewDownloadTranslator(), PDFCause: h.flow.cfg.PDFCause, GenerateCause: tr,
		Running: NewRunning(), Logger: h.log,
		Reduce: ReducePasses{
			Dedupe: reduce.NewDedupePass(h.store, emb, prov, reduce.EngineConfig{
				Engine: eng, Flow: Kind, EmbedCause: tr, JudgeCause: tr,
			}, reduce.Config{}, h.log),
			Relevance: reduce.NewRelevancePass(h.store, prov, nil, h.store, reduce.RelevanceEngine{
				Engine: eng, Flow: Kind, LocalCause: tr, APICause: tr,
			}, reduce.RelevanceConfig{}, h.log),
			Quality:                reduce.NewQualityPass(h.store, h.log),
			Selection:              reduce.NewSelectionPass(h.store, h.store, h.log),
			TargetQuestionsDefault: 5,
		},
	}
	return New(cfg)
}

func TestFlow_RequestBodiesMatchGolden(t *testing.T) {
	golden := readGoldenRequests(t)

	// Corrida 1: fase 1 con 2 chunks para capturar digest_chunk (2), digest_chunk_retry (2),
	// los 5 propose_<tipo> + 5 propose_<tipo>_retry (10), y verify_candidate + verify_candidate_retry (2).
	t.Run("phase1 digest propose verify", func(t *testing.T) {
		var mu sync.Mutex
		seen := map[string]int{}
		rec := &rawHTTPRecorder{
			respond: func(path string, _ int, prompt string) (int, string) {
				if path == "/api/embed" {
					return 200, `{"embeddings":[[1,0],[0,1]]}`
				}
				mu.Lock()
				defer mu.Unlock()
				respJSON := `{"version":1,"chunk_topic":"tema","summary":"s","main_ideas":["idea uno"],"secondary_ideas":["idea dos"],"candidates":[]}`
				switch {
				case strings.Contains(prompt, "produces SOLO dos cosas"):
					seen["a1"]++
				case strings.Contains(prompt, "extraes SOLO sus ideas"):
					seen["a2"]++
					if seen["a2"] == 2 {
						// Falla calidad en try 1 del chunk 2 para disparar digest_chunk_retry (A1+A2 a 0.3 y seed 7919).
						return 200, `{"response":"not-json","done":true}`
					}
				case strings.HasPrefix(prompt, "Eres un generador de preguntas"):
					seen["prop"]++
					if strings.Contains(prompt, `"question_type" es SIEMPRE "multiple_choice"`) {
						seen["mc"]++
						if seen["mc"] == 1 {
							return 200, `{"response":"bad","done":true}`
						}
						if seen["mc"] == 2 {
							return 200, `{"response":"{\"candidates\":[{\"version\":1,\"question_type\":\"multiple_choice\",\"question_text\":\"¿Cuál es la idea uno?\",\"options\":[\"idea uno\",\"idea dos\",\"tema\",\"otra\"],\"correct_answer\":\"idea uno\",\"source_ideas\":[\"idea uno\"]}]}","done":true}`
						}
					} else if seen["prop"]%2 == 1 && seen["prop"] <= 10 {
						// En chunk 1, try 1 de cada uno de los otros 4 tipos falla calidad para disparar _retry.
						return 200, `{"response":"bad","done":true}`
					}
				case strings.HasPrefix(prompt, "Eres un verificador de preguntas"):
					seen["ver"]++
					if seen["ver"] == 1 {
						return 200, `{"response":"bad","done":true}`
					}
					return 200, `{"response":"{\"verdict\":\"supported\"}","done":true}`
				case strings.Contains(prompt, "CLASIFICAS qué tan relacionada"):
					return 200, `{"response":"{\"category\":\"central\",\"rationale\":\"ok\"}","done":true}`
				}
				out, _ := json.Marshal(map[string]any{"response": respJSON, "done": true})
				return 200, string(out)
			},
		}
		srv := httptest.NewServer(rec.handler(t))
		defer srv.Close()

		h := newTestHarness(t)
		prev := "resumen previo"
		h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "pending", Phase: 0, ChunkCounts: map[string]int{"pending": 2}}
		h.store.pendingChunks = []*m2m.NextChunk{
			{ChunkID: "c1", JobID: "job-1", Seq: 0, ChunkText: "texto del trozo", PrevSummary: &prev, Status: "pending"},
			{ChunkID: "c2", JobID: "job-1", Seq: 1, ChunkText: "texto del trozo", PrevSummary: nil, Status: "pending"},
		}
		fl := newGoldenFlow(t, srv.URL, h)
		if err := fl.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}

		assertBodyMatches := func(gotIdx int, goldenName string, goldenIdx int) {
			t.Helper()
			if gotIdx >= len(rec.captured) {
				t.Fatalf("faltan requests capturadas: idx=%d, total=%d (%s)", gotIdx, len(rec.captured), goldenName)
			}
			want := golden[goldenName][goldenIdx].Body
			if rec.captured[gotIdx].Body != want {
				t.Errorf("%s[%d] (capturada %d) difiere del golden:\n got: %s\nwant: %s", goldenName, goldenIdx, gotIdx, rec.captured[gotIdx].Body, want)
			}
		}
		// Chunk 1: A1 (0), A2 (1), 5 propose plain+retry (2..11), verify plain+retry (12, 13).
		// Chunk 2: A1 (14), A2 fail (15), A1 retry (16), A2 retry (17).
		assertBodyMatches(0, "digest_chunk", 0)
		assertBodyMatches(1, "digest_chunk", 1)
		for i, qt := range llm.ProposeQuestionTypes() {
			assertBodyMatches(2+2*i, "propose_"+qt, 0)
			assertBodyMatches(3+2*i, "propose_"+qt+"_retry", 0)
		}
		assertBodyMatches(12, "verify_candidate", 0)
		assertBodyMatches(13, "verify_candidate_retry", 0)
		assertBodyMatches(16, "digest_chunk_retry", 0)
		assertBodyMatches(17, "digest_chunk_retry", 1)
	})

	// Corrida 2: embed(["uno", "dos"]) y score_relevance (try 1 y retry).
	t.Run("phase2 embed and score_relevance", func(t *testing.T) {
		var scoreCalls int
		rec := &rawHTTPRecorder{
			respond: func(path string, _ int, _ string) (int, string) {
				if path == "/api/embed" {
					return 200, `{"embeddings":[[1,0],[0,1]]}`
				}
				scoreCalls++
				if scoreCalls == 1 {
					return 200, `{"response":"bad","done":true}`
				}
				return 200, `{"response":"{\"category\":\"central\",\"rationale\":\"ok\"}","done":true}`
			},
		}
		srv := httptest.NewServer(rec.handler(t))
		defer srv.Close()

		h := newTestHarness(t)
		h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
		h.store.candidates = []m2m.CandidateRecord{
			makeCandidateRecord("c1", "ch1", 0, "open_ended", "uno", nil, "a"),
			makeCandidateRecord("c2", "ch1", 1, "open_ended", "dos", nil, "a"),
		}
		fl := newGoldenFlow(t, srv.URL, h)
		if err := fl.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process falló: %v", err)
		}
		if len(rec.captured) < 3 {
			t.Fatalf("se esperaban ≥3 requests (embed + score try1 + score try2), got %d", len(rec.captured))
		}
		if rec.captured[0].Body != golden["embed"][0].Body {
			t.Errorf("embed difiere del golden:\n got: %s\nwant: %s", rec.captured[0].Body, golden["embed"][0].Body)
		}

		// Verifica score_relevance exacto con QuestionText="q", MainIdeas=["a"].
		rec.captured = nil
		scoreCalls = 0
		h.store.job = &m2m.PipelineJob{JobID: "job-2", MaterialID: "mat-1", Status: "processing", Phase: 1}
		c := makeCandidateRecord("c3", "ch1", 0, "open_ended", "q", nil, "a")
		c.Embedding = []byte(`[1,0]`)
		h.store.candidates = []m2m.CandidateRecord{c}
		if err := fl.Process(context.Background(), eventPayload("job-2", "mat-1", "school-1")); err != nil {
			t.Fatalf("Process score_relevance falló: %v", err)
		}
		if len(rec.captured) != 2 {
			t.Fatalf("score_relevance debía hacer 2 llamadas (try1 + retry), got %d", len(rec.captured))
		}
		for i := range rec.captured {
			if rec.captured[i].Body != golden["score_relevance"][0].Body {
				t.Errorf("score_relevance try %d difiere del golden:\n got: %s\nwant: %s", i+1, rec.captured[i].Body, golden["score_relevance"][0].Body)
			}
		}
	})
}

func TestFlow_JudgePairBodiesMatchProvider(t *testing.T) {
	var judgeCalls int
	rec := &rawHTTPRecorder{
		respond: func(_ string, _ int, _ string) (int, string) {
			judgeCalls++
			if judgeCalls == 1 {
				return 200, `{"response":"bad","done":true}`
			}
			return 200, `{"response":"{\"verdict\":\"incorrect\",\"score\":0,\"feedback\":\"distintas\"}","done":true}`
		},
	}
	srv := httptest.NewServer(rec.handler(t))
	defer srv.Close()

	h := newTestHarness(t)
	h.store.job = &m2m.PipelineJob{JobID: "job-1", MaterialID: "mat-1", Status: "processing", Phase: 1}
	c1 := makeCandidateRecord("c1", "ch1", 0, "open_ended", "pregunta uno", nil, "a")
	c1.Embedding = []byte(`[1,0]`)
	c2 := makeCandidateRecord("c2", "ch1", 1, "open_ended", "pregunta dos", nil, "a")
	c2.Embedding = []byte(`[1,1]`) // coseno ≈ 0.707 en [0.50, 0.93)
	h.store.candidates = []m2m.CandidateRecord{c1, c2}

	fl := newGoldenFlow(t, srv.URL, h)
	// Evitar que relevance llame /api/generate después de dedupe usando score ya presente? No, si Score!=nil saltaría dedupe.
	// Así que respondemos score_relevance válido en llamadas 3 y 4 y tomamos las 2 primeras capturas (judge_pair).
	rec.respond = func(_ string, _ int, prompt string) (int, string) {
		if strings.Contains(prompt, "CLASIFICAS qué tan relacionada") {
			return 200, `{"response":"{\"category\":\"central\",\"rationale\":\"ok\"}","done":true}`
		}
		judgeCalls++
		if judgeCalls == 1 {
			return 200, `{"response":"bad","done":true}`
		}
		return 200, `{"response":"{\"verdict\":\"incorrect\",\"score\":0,\"feedback\":\"distintas\"}","done":true}`
	}

	if err := fl.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process falló: %v", err)
	}
	if len(rec.captured) < 2 {
		t.Fatalf("se esperaban ≥2 llamadas de judge_pair, got %d", len(rec.captured))
	}
	flowBodies := []string{rec.captured[0].Body, rec.captured[1].Body}

	// Capturar llamada directa al provider.JudgePairEquivalence con los mismos args.
	rec.captured = nil
	gen, _ := policy.Default().Assigned("material", policy.ClassGenerate)
	directProv := ollama.New(ollama.Config{
		BaseURL: srv.URL, Model: "golden-model", Temperature: 0, KeepAlive: 0, OutputCaps: gen.OutputCaps,
	})
	retryTemp := 0.3
	_, _ = directProv.JudgePairEquivalence(context.Background(), llm.PairEquivalenceRequest{
		QuestionText: "pregunta uno", Expected: "pregunta uno", Candidate: "pregunta dos", Language: "es",
	})
	_, _ = directProv.JudgePairEquivalence(context.Background(), llm.PairEquivalenceRequest{
		QuestionText: "pregunta uno", Expected: "pregunta uno", Candidate: "pregunta dos", Language: "es", Temperature: &retryTemp,
	})
	if len(rec.captured) != 2 {
		t.Fatalf("llamadas directas esperadas=2, got %d", len(rec.captured))
	}
	for i := range flowBodies {
		if flowBodies[i] != rec.captured[i].Body {
			t.Errorf("judge_pair intento %d del flow difiere del provider directo:\n got: %s\nwant: %s", i+1, flowBodies[i], rec.captured[i].Body)
		}
	}
	_ = flow.Proceed
}
