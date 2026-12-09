package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

func TestRecorder_TakePerCase(t *testing.T) {
	var none *callRecorder
	if none.observer() != nil || none.take() != nil || none.ollamaPS() != nil {
		t.Fatal("a nil recorder records nothing and gives no observer")
	}

	rec := newCallRecorder("")
	obs := rec.observer()
	obs(llm.ModelCall{Kind: llm.CallReviewAnswer, Status: 200})
	obs(llm.ModelCall{Kind: llm.CallExtractIdeas, Status: 200})
	first := rec.take()
	obs(llm.ModelCall{Kind: llm.CallCheckCriterion, Status: 200})
	second := rec.take()
	third := rec.take()

	if len(first) != 2 || first[0].Kind != "review_answer" || first[1].Kind != "extract_ideas" {
		t.Errorf("first case: %+v", first)
	}
	if len(second) != 1 || second[0].Kind != "check_criterion" {
		t.Errorf("what belongs to one case must not pass to the next: %+v", second)
	}
	if third == nil || len(third) != 0 {
		t.Errorf("an empty case is an empty list, not null: %#v", third)
	}
}

func TestRecorder_KeepsOnlyTellingOutputs(t *testing.T) {
	rec := newCallRecorder("")
	obs := rec.observer()
	validA1 := `{"version":1,"chunk_topic":"t","summary":"s"}`
	validA2 := `{"version":1,"main_ideas":["a"]}`
	// DigestChunk: A1, A2 invalid, then the quality retry repeats A1 and A2 at 0.3.
	obs(llm.ModelCall{Kind: llm.CallDigestSummary, Temperature: 0, Status: 200, DoneReason: "stop", Output: validA1})
	obs(llm.ModelCall{Kind: llm.CallDigestIdeas, Temperature: 0, Status: 200, DoneReason: "stop", Output: "no es json"})
	obs(llm.ModelCall{Kind: llm.CallDigestSummary, Temperature: 0.3, Status: 200, DoneReason: "stop", Output: validA1})
	obs(llm.ModelCall{Kind: llm.CallDigestIdeas, Temperature: 0.3, Status: 200, DoneReason: "stop", Output: validA2})
	// A length cut with valid-looking JSON, a plain good call, a repeat-limit 500, an embed.
	obs(llm.ModelCall{Kind: llm.CallProposeTrueFalse, Status: 200, DoneReason: "length", Output: `{"candidates":[]}`})
	obs(llm.ModelCall{Kind: llm.CallScoreRelevance, Status: 200, DoneReason: "stop", Output: `{"score":1}`})
	obs(llm.ModelCall{Kind: llm.CallJudgePair, Status: 500, ErrorKind: llm.CallErrorRepeatLimit})
	obs(llm.ModelCall{Kind: llm.CallEmbed, Status: 200})

	got := rec.take()
	wantKept := []bool{true, true, false, false, true, false, false, false}
	if len(got) != len(wantKept) {
		t.Fatalf("expected %d entries, got %d", len(wantKept), len(got))
	}
	for i, keep := range wantKept {
		if (got[i].Output != "") != keep {
			t.Errorf("entry %d (%s, t=%.1f): output kept=%v, want %v", i, got[i].Kind, got[i].Temperature, got[i].Output != "", keep)
		}
	}
	if got[1].Output != "no es json" {
		t.Errorf("the first A2 keeps its text verbatim: %q", got[1].Output)
	}
}

func TestCallSummary_ByKind(t *testing.T) {
	cached := 50
	mk := func(kind llm.CallKind, prompt, eval int, evalMS, wallMS, loadMS int64) modelCallRun {
		return modelCallRun{Kind: string(kind), Status: 200, PromptEvalCount: prompt, EvalCount: eval,
			EvalDurationMS: evalMS, WallMS: wallMS, LoadDurationMS: loadMS, DoneReason: "stop"}
	}
	caseA := []modelCallRun{
		mk(llm.CallReviewAnswer, 100, 10, 1000, 1200, 0),
		mk(llm.CallReviewAnswer, 300, 30, 2000, 2500, 1500),
		mk(llm.CallEmbed, 9, 0, 0, 40, 0),
	}
	caseA[0].PromptEvalCachedCount = &cached
	caseA[1].DoneReason = "length"
	caseB := []modelCallRun{
		mk(llm.CallReviewAnswer, 200, 20, 1000, 1500, 0),
		{Kind: string(llm.CallReviewAnswer), Status: 500, ErrorKind: llm.CallErrorRepeatLimit, WallMS: 9000},
		{Kind: string(llm.CallExtractIdeas), Status: 503, ErrorKind: llm.CallErrorHTTPStatus, WallMS: 5},
	}

	rows, md := summarizeCalls(caseA, caseB)
	if len(rows) != 3 || rows[0].Kind != "review_answer" || rows[1].Kind != "extract_ideas" || rows[2].Kind != "embed" {
		t.Fatalf("rows out of the fixed order: %+v", rows)
	}
	r := rows[0]
	if r.Calls != 4 || r.Answered != 3 || r.RepeatLimit != 1 || r.OtherFailures != 0 {
		t.Errorf("counts: %+v", r)
	}
	if r.PromptEvalMedian != 200 || r.PromptEvalMax != 300 || r.CachedMedian == nil || *r.CachedMedian != 50 {
		t.Errorf("prompt: %+v", r)
	}
	if r.EvalMedian != 20 || r.EvalP95 != 30 || r.EvalMax != 30 {
		t.Errorf("eval: median=%v p95=%d max=%d", r.EvalMedian, r.EvalP95, r.EvalMax)
	}
	// Only the ones that stopped on their own: 10 and 20 (the 30 was cut by length).
	if r.EvalStopP95 != 20 || r.EvalStopMax != 20 {
		t.Errorf("eval with stop: p95=%d max=%d", r.EvalStopP95, r.EvalStopMax)
	}
	// Speeds 10, 15, 20 tok/s.
	if r.EvalTokensPerSecMed != 15 {
		t.Errorf("tokens/s median: %v", r.EvalTokensPerSecMed)
	}
	// Wall over every call, the cut included: 1200, 1500, 2500, 9000.
	if r.LoadMaxMS != 1500 || r.WallP95MS != 9000 || r.WallMaxMS != 9000 {
		t.Errorf("load/wall: %+v", r)
	}
	if r.DoneReasons["stop"] != 2 || r.DoneReasons["length"] != 1 {
		t.Errorf("done reasons: %v", r.DoneReasons)
	}
	if rows[1].OtherFailures != 1 || rows[1].Answered != 0 {
		t.Errorf("failures: %+v", rows[1])
	}
	if !strings.Contains(md, "| review_answer | 4 | 3 | 200 / 300 | 50 | 20 / 30 / 30 | 20 / 20 | 15.0 | 1500 | 9000 / 9000 | length:1 stop:2 | 1 | 0 |") {
		t.Errorf("markdown row:\n%s", md)
	}
	if strings.Index(md, "| review_answer") > strings.Index(md, "| embed") {
		t.Errorf("the table keeps the fixed order:\n%s", md)
	}
}

// fakeOllama answers /api/generate with a verdict that passes every review schema and
// with Ollama's metrics.
func fakeOllama(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"model":"m","response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\",\"ideas\":[\"a\"]}",` +
			`"done":true,"done_reason":"stop","total_duration":1500000000,"load_duration":20000000,"prompt_eval_count":700,` +
			`"prompt_eval_cached_count":512,"prompt_eval_duration":200000000,"eval_count":24,"eval_duration":1200000000}`))
	}))
}

// readRun reads back what writeRun wrote.
func readRun(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if testing.Verbose() {
		t.Logf("%s:\n%s", path, raw)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func kindsOf(t *testing.T, calls any) []string {
	t.Helper()
	list, ok := calls.([]any)
	if !ok {
		t.Fatalf("model_calls is not a list: %#v", calls)
	}
	var out []string
	for _, c := range list {
		m := c.(map[string]any)
		for _, field := range []string{"status", "prompt_eval_count", "eval_count", "load_duration_ms",
			"prompt_eval_duration_ms", "eval_duration_ms", "total_duration_ms", "wall_ms", "temperature"} {
			if _, ok := m[field]; !ok {
				t.Errorf("entry without %s: %v", field, m)
			}
		}
		out = append(out, m["kind"].(string))
	}
	return out
}

// TestBankRun_JSONCarriesCallTimings is CA-MINT.2: the real Ollama provider against a
// stand-in server, a short case and an open one with criteria, and the file writeRun
// leaves carries model_calls per call and call_summary.
func TestBankRun_JSONCarriesCallTimings(t *testing.T) {
	srv := fakeOllama(t)
	defer srv.Close()
	rec := newCallRecorder(srv.URL)
	p := ollama.New(ollama.Config{BaseURL: srv.URL, Model: "m", OnCall: rec.observer()})

	cases := []bankCase{
		{ID: "short-1", Kind: "short", Category: "c", Question: "¿Capital de Chile?", Expected: "Santiago",
			Student: "Santiago de Chile", Label: "correct"},
		{ID: "long-1", Kind: "long", Category: "c", Question: "Explica la fotosíntesis", Expected: "luz y clorofila",
			Student: "las plantas usan la luz", Label: "correct",
			LLMPrep: json.RawMessage(`{"version":1,"question_type":"open_ended","question_intent":"i",` +
				`"main_ideas":["luz"],"secondary_ideas":[],"valid_variants":[],"criteria":["menciona la luz","menciona la clorofila"]}`)},
	}
	var runs []bankCaseRun
	for _, c := range cases {
		runs = append(runs, runBankCase(testBankEngine(t), p, ollama.NewTranslator(nil, nil), c, quietLog(), rec))
	}
	summary, md := summarizeBankCalls(runs)
	info := runInfo{Mode: "bank", Provider: "local", Model: "m"}
	info.OllamaPS = rec.ollamaPS() // the stand-in has no /api/ps: saved without the field
	path, err := writeRun(t.TempDir(), info, bankRunData{Cases: runs, CallSummary: summary, CallMarkdown: md})
	if err != nil {
		t.Fatal(err)
	}

	doc := readRun(t, path)
	data := doc["data"].(map[string]any)
	got := data["cases"].([]any)
	shortKinds := kindsOf(t, got[0].(map[string]any)["model_calls"])
	longKinds := kindsOf(t, got[1].(map[string]any)["model_calls"])
	if len(shortKinds) == 0 || shortKinds[len(shortKinds)-1] != "review_answer" {
		t.Errorf("short case kinds: %v", shortKinds)
	}
	// CA-MINT.2: tokens in and out, timings and the end reason, per call, with values.
	first := got[0].(map[string]any)["model_calls"].([]any)[0].(map[string]any)
	for field, want := range map[string]any{
		"prompt_eval_count": float64(700), "prompt_eval_cached_count": float64(512), "eval_count": float64(24),
		"load_duration_ms": float64(20), "prompt_eval_duration_ms": float64(200), "eval_duration_ms": float64(1200),
		"total_duration_ms": float64(1500), "done_reason": "stop", "status": float64(200),
	} {
		if first[field] != want {
			t.Errorf("model_calls[0].%s = %v, want %v", field, first[field], want)
		}
	}
	criteria := 0
	for _, k := range longKinds {
		if k == "check_criterion" {
			criteria++
		}
	}
	if criteria != 2 {
		t.Errorf("open case: one check_criterion per criterion, got %v", longKinds)
	}
	if rows, ok := data["call_summary"].([]any); !ok || len(rows) == 0 {
		t.Errorf("call_summary missing: %v", data["call_summary"])
	}
	if !strings.Contains(data["call_markdown"].(string), "| check_criterion | 2 | 2 |") {
		t.Errorf("call markdown:\n%s", data["call_markdown"])
	}
	if _, ok := doc["run"].(map[string]any)["ollama_ps"]; ok {
		t.Error("a failed /api/ps leaves no ollama_ps")
	}
}

// recordingModel is the rail's model stand-in feeding the recorder, as the Ollama
// provider would: one record per request (two for DigestChunk).
type recordingModel struct {
	inner railModel
	obs   llm.ModelCallObserver
}

func (m *recordingModel) record(kind llm.CallKind) {
	m.obs(llm.ModelCall{Kind: kind, Model: "fake", Status: 200, PromptEvalCount: 400, EvalCount: 60,
		EvalDuration: 3 * time.Second, TotalDuration: 3200 * time.Millisecond, Wall: 3300 * time.Millisecond,
		DoneReason: "stop", Output: "{}"})
}

func (m *recordingModel) Name() string { return "recording" }

func (m *recordingModel) DigestChunk(ctx context.Context, in llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
	m.record(llm.CallDigestSummary)
	m.record(llm.CallDigestIdeas)
	return m.inner.DigestChunk(ctx, in)
}

func (m *recordingModel) ProposeQuestions(ctx context.Context, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
	kind, _ := llm.ProposeCallKind(in.QuestionType)
	m.record(kind)
	return m.inner.ProposeQuestions(ctx, in)
}

func (m *recordingModel) VerifyCandidate(ctx context.Context, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
	m.record(llm.CallVerifyCandidate)
	return m.inner.VerifyCandidate(ctx, req)
}

func (m *recordingModel) JudgePairEquivalence(ctx context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	m.record(llm.CallJudgePair)
	return m.inner.JudgePairEquivalence(ctx, req)
}

func (m *recordingModel) ScoreRelevance(ctx context.Context, req llm.RelevanceRequest) (llm.RelevanceResult, error) {
	m.record(llm.CallScoreRelevance)
	return m.inner.ScoreRelevance(ctx, req)
}

func TestMaterialRun_JSONCarriesCallTimings(t *testing.T) {
	rec := newCallRecorder("")
	deps := testDeps(&recordingModel{inner: workingModel(), obs: rec.observer()})
	deps.calls = rec

	c := prepareTestCase(t)
	run := runMaterialCase(context.Background(), deps, c)
	data := materialRunData{Cases: []materialCaseRun{run}}
	data.CallSummary, data.CallMarkdown = summarizeMaterialCalls(data.Cases)
	path, err := writeRun(t.TempDir(), runInfo{Mode: "material", Model: "fake"}, data)
	if err != nil {
		t.Fatal(err)
	}

	doc := readRun(t, path)
	gotCase := doc["data"].(map[string]any)["cases"].([]any)[0].(map[string]any)
	kinds := kindsOf(t, gotCase["model_calls"])
	if len(kinds) < 3 || kinds[0] != "digest_summary" || kinds[1] != "digest_ideas" {
		t.Errorf("case kinds: %v", kinds)
	}
	if len(rec.take()) != 0 {
		t.Error("the case handed over all its calls")
	}
	written := doc["data"].(map[string]any)
	callMD, _ := written["call_markdown"].(string)
	if !strings.Contains(callMD, "| digest_summary |") || !strings.Contains(callMD, "| propose_open_ended |") {
		t.Errorf("call markdown in the file:\n%s", callMD)
	}
	if rows, ok := written["call_summary"].([]any); !ok || len(rows) == 0 {
		t.Errorf("call_summary missing in the file: %v", written["call_summary"])
	}
}

func TestOllamaPS_InHeader(t *testing.T) {
	ps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ps" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"gemma4:e4b","model":"gemma4:e4b","size":9600000000,` +
			`"size_vram":4100000000,"context_length":8192,"expires_at":"2026-12-05T13:00:00Z"}]}`))
	}))
	defer ps.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer down.Close()

	info := runInfo{Mode: "bank", Model: "gemma4:e4b"}
	info.OllamaPS = newCallRecorder(ps.URL).ollamaPS()
	path, err := writeRun(t.TempDir(), info, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	header := readRun(t, path)["run"].(map[string]any)
	models, ok := header["ollama_ps"].([]any)
	if !ok || len(models) != 1 {
		t.Fatalf("ollama_ps: %v", header["ollama_ps"])
	}
	m := models[0].(map[string]any)
	if m["context_length"] != float64(8192) || m["size"] != float64(9600000000) || m["size_vram"] != float64(4100000000) {
		t.Errorf("model: %v", m)
	}

	info.OllamaPS = newCallRecorder(down.URL).ollamaPS()
	path, err = writeRun(t.TempDir(), info, map[string]any{})
	if err != nil {
		t.Fatalf("the run is saved even when /api/ps fails: %v", err)
	}
	if _, ok := readRun(t, path)["run"].(map[string]any)["ollama_ps"]; ok {
		t.Error("a failed /api/ps leaves no ollama_ps")
	}
}
