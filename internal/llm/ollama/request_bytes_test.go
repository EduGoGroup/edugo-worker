package ollama

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// updateRequestBytes rewrites the golden file. Only a ficha that changes a request on
// purpose regenerates it, and says what changed (AR-MINT.2, §2).
var updateRequestBytes = flag.Bool("update-request-bytes", false, "rewrite testdata/request_bytes.golden.json")

const requestBytesGolden = "testdata/request_bytes.golden.json"

// capturedRequest is one request as it left the client: method, path, content type and
// the body as raw bytes (a string keeps them byte for byte, field order included).
type capturedRequest struct {
	Name        string `json:"name"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	Body        string `json:"body"`
}

// universalModelOutput parses for every call the client makes, so DigestChunk reaches
// its second call (A2) and every method runs to the end.
const universalModelOutput = `{"version":1,"chunk_topic":"t","summary":"s","main_ideas":["a"],"secondary_ideas":[],` +
	`"verdict":"correct","score":1,"feedback":"ok","ideas":["a"],"rationale":"r","candidates":[]}`

// bytesRecorder is an Ollama stand-in that keeps every request raw.
type bytesRecorder struct {
	mu       sync.Mutex
	captured []capturedRequest
	name     string
}

func (b *bytesRecorder) setName(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.name = name
}

func (b *bytesRecorder) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		b.mu.Lock()
		b.captured = append(b.captured, capturedRequest{
			Name: b.name, Method: r.Method, Path: r.URL.Path,
			ContentType: r.Header.Get("Content-Type"), Body: string(raw),
		})
		b.mu.Unlock()
		if r.URL.Path == "/api/embed" {
			_, _ = w.Write([]byte(`{"embeddings":[[0.1,0.2],[0.3,0.4]]}`))
			return
		}
		out, _ := json.Marshal(generateResponse{Response: universalModelOutput, Done: true})
		_, _ = w.Write(out)
	})
}

// TestRequestBytes_MatchGolden pins the bytes of every request the Ollama client sends:
// every generation kind, the temperature (and seed) retries, and embed. Telemetry must
// not change a single byte (AR-MINT.2).
func TestRequestBytes_MatchGolden(t *testing.T) {
	// Without an observer (today's behaviour) and with one: the bytes are the same.
	t.Run("without observer", func(t *testing.T) { checkRequestBytes(t, nil) })
	t.Run("with observer", func(t *testing.T) {
		checkRequestBytes(t, func(llm.ModelCall) {})
	})
}

func checkRequestBytes(t *testing.T, onCall llm.ModelCallObserver) {
	t.Helper()
	got := captureRequests(t, onCall, 0)

	gotBytes, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	gotBytes = append(gotBytes, '\n')
	if *updateRequestBytes && onCall == nil {
		if err := os.MkdirAll(filepath.Dir(requestBytesGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(requestBytesGolden, gotBytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wantReqs := readGolden(t)
	if len(wantReqs) != len(got) {
		t.Fatalf("golden has %d requests, the client sent %d", len(wantReqs), len(got))
	}
	for i := range got {
		if got[i] != wantReqs[i] {
			t.Errorf("request %d (%s) differs from the golden:\n got: %+v\nwant: %+v", i, got[i].Name, got[i], wantReqs[i])
		}
	}
}

// readGolden reads the pinned requests of AR-MINT.2.
func readGolden(t *testing.T) []capturedRequest {
	t.Helper()
	want, err := os.ReadFile(requestBytesGolden)
	if err != nil {
		t.Fatalf("reading golden (generate it with -update-request-bytes): %v", err)
	}
	var wantReqs []capturedRequest
	if err := json.Unmarshal(want, &wantReqs); err != nil {
		t.Fatalf("golden not parseable: %v", err)
	}
	return wantReqs
}

// TestRequestBytes_OnlyKeepAliveAdded pins what AR-MINT.3 changes in today's requests:
// with a keep_alive of 30 minutes, every body of the AR-MINT.2 golden gets
// `,"keep_alive":"30m0s"` before its last brace and nothing else; with zero, the body
// is the golden one. The golden file itself does not change.
func TestRequestBytes_OnlyKeepAliveAdded(t *testing.T) {
	golden := readGolden(t)
	t.Run("zero keep_alive is the golden", func(t *testing.T) {
		got := captureRequests(t, nil, 0)
		if len(got) != len(golden) {
			t.Fatalf("golden has %d requests, the client sent %d", len(golden), len(got))
		}
		for i := range got {
			if got[i] != golden[i] {
				t.Errorf("request %d (%s) differs from the golden:\n got: %s\nwant: %s", i, got[i].Name, got[i].Body, golden[i].Body)
			}
		}
	})
	t.Run("30m adds only the suffix", func(t *testing.T) {
		got := captureRequests(t, nil, 30*time.Minute)
		if len(got) != len(golden) {
			t.Fatalf("golden has %d requests, the client sent %d", len(golden), len(got))
		}
		const suffix = `,"keep_alive":"30m0s"}`
		for i := range got {
			want := golden[i]
			if !strings.HasSuffix(want.Body, "}") {
				t.Fatalf("golden body %d does not end in a brace", i)
			}
			want.Body = strings.TrimSuffix(want.Body, "}") + suffix
			if got[i] != want {
				t.Errorf("request %d (%s): only the keep_alive suffix may change:\n got: %s\nwant: %s", i, got[i].Name, got[i].Body, want.Body)
			}
		}
	})
}

// captureRequests runs every request kind of the client against a recording stand-in
// and returns them as they left, in order.
func captureRequests(t *testing.T, onCall llm.ModelCallObserver, keepAlive time.Duration) []capturedRequest {
	t.Helper()
	rec := &bytesRecorder{}
	srv := httptest.NewServer(rec.handler(t))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, Model: "golden-model", Temperature: 0, OnCall: onCall, KeepAlive: keepAlive, OutputCaps: defaultOutputCaps(t)})
	emb := NewEmbedder(EmbedConfig{BaseURL: srv.URL, Model: "golden-embed", OnCall: onCall, KeepAlive: keepAlive})
	ctx := context.Background()
	retry := 0.3
	prev := "resumen previo"
	artifacts := materialpipeline.ChunkArtifactsV1{
		Version: 1, MainIdeas: []string{"idea uno"}, SecondaryIdeas: []string{"idea dos"}, ChunkTopic: "tema",
	}

	calls := []struct {
		name string
		run  func() error
	}{
		{"generate_assessment", func() error {
			_, err := p.GenerateAssessment(ctx, llm.MaterialInput{Title: "T", Content: "contenido", SubjectHint: "historia"},
				llm.GenerationParams{NumQuestions: 3, Language: "es", Difficulty: "media", QuestionTypes: []string{"short_answer"}})
			return err
		}},
		{"review_answer_short", func() error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer,
				QuestionText: "¿Capital de Chile?", ExpectedAnswer: "Santiago", StudentAnswer: "santiago", Language: "es"})
			return err
		}},
		{"review_answer_open", func() error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeOpenEnded,
				QuestionText: "Explica la fotosíntesis", Rubric: "luz y clorofila", StudentAnswer: "las plantas usan luz",
				Language: "es", Prep: &llm.ReviewPrep{QuestionIntent: "i", MainIdeas: []string{"luz"}}})
			return err
		}},
		{"review_answer_retry", func() error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer,
				QuestionText: "q", ExpectedAnswer: "e", StudentAnswer: "s", Temperature: &retry})
			return err
		}},
		{"prepare_question", func() error {
			_, err := p.PrepareQuestion(ctx, llm.PrepRequest{QuestionType: llm.QuestionTypeOpenEnded,
				QuestionText: "q", CorrectAnswer: "c", Explanation: "e", Feedback: "f", Language: "es"})
			return err
		}},
		{"judge_pair", func() error {
			_, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{QuestionText: "q", Expected: "a", Candidate: "b", Language: "es"})
			return err
		}},
		{"check_criterion", func() error {
			_, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{QuestionText: "q", ExpectedAnswer: "e",
				Criterion: "c", StudentAnswer: "s", ExtractedIdeas: []string{"x"}, Language: "es"})
			return err
		}},
		{"extract_ideas", func() error {
			_, err := p.ExtractIdeas(ctx, llm.ExtractIdeasRequest{QuestionText: "q", StudentAnswer: "s", Language: "es"})
			return err
		}},
		{"score_relevance", func() error {
			_, err := p.ScoreRelevance(ctx, llm.RelevanceRequest{QuestionText: "q", MainIdeas: []string{"a"}, Language: "es"})
			return err
		}},
		{"digest_chunk", func() error {
			_, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "texto del trozo", PrevSummary: &prev, Language: "es"})
			return err
		}},
		{"digest_chunk_retry", func() error {
			_, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "texto del trozo", Language: "es", Temperature: &retry})
			return err
		}},
	}
	// «Preguntar» por tipo (HU-WORKER.5): five calls, each plain and retry, where the
	// single call used to be.
	for _, qt := range llm.ProposeQuestionTypes() {
		for _, temp := range []*float64{nil, &retry} {
			name := "propose_" + qt
			if temp != nil {
				name += "_retry"
			}
			calls = append(calls, struct {
				name string
				run  func() error
			}{name, func() error {
				_, err := p.ProposeQuestions(ctx, llm.ProposeQuestionsInput{Artifacts: artifacts, QuestionType: qt, Language: "es", Temperature: temp})
				return err
			}})
		}
	}
	// The verifier of each candidate (HU-WORKER.5, D2), plain and retry.
	verifyReq := llm.VerifyCandidateRequest{
		Ideas: []string{"idea uno", "idea dos"},
		Candidate: materialpipeline.CandidatePayloadV1{Version: 1, QuestionType: "multiple_choice", QuestionText: "¿Cuál es la idea uno?",
			Options: []string{"idea uno", "idea dos", "tema", "otra"}, CorrectAnswer: json.RawMessage(`"idea uno"`)},
		Language: "es",
	}
	for _, temp := range []*float64{nil, &retry} {
		name := "verify_candidate"
		if temp != nil {
			name += "_retry"
		}
		req := verifyReq
		req.Temperature = temp
		calls = append(calls, struct {
			name string
			run  func() error
		}{name, func() error {
			_, err := p.VerifyCandidate(ctx, req)
			return err
		}})
	}
	calls = append(calls, struct {
		name string
		run  func() error
	}{"embed", func() error {
		_, err := emb.Embed(ctx, []string{"uno", "dos"})
		return err
	}})
	for _, c := range calls {
		rec.setName(c.name)
		// The method's own verdict on the stand-in output is not what this test pins.
		_ = c.run()
	}

	rec.mu.Lock()
	got := rec.captured
	rec.mu.Unlock()
	// Twenty-four calls, two of them DigestChunk with two requests each.
	if len(got) != 26 {
		t.Fatalf("expected 26 requests, got %d", len(got))
	}
	return got
}
