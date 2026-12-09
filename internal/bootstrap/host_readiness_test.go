package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

type manualTicker struct{ ch chan time.Time }

func newManualTicker() *manualTicker        { return &manualTicker{ch: make(chan time.Time, 16)} }
func (m *manualTicker) C() <-chan time.Time { return m.ch }
func (m *manualTicker) Stop()               {}
func (m *manualTicker) tick() {
	select {
	case m.ch <- time.Now():
	default:
	}
}

type tickerPool struct {
	mu  sync.Mutex
	all []*manualTicker
}

func (p *tickerPool) next(time.Duration) readiness.Ticker {
	tk := newManualTicker()
	p.mu.Lock()
	p.all = append(p.all, tk)
	p.mu.Unlock()
	return tk
}

func (p *tickerPool) tickAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tk := range p.all {
		tk.tick()
	}
}

func waitForCondition(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", desc)
}

func countLines(log *lineLogger, msg string) int {
	log.mu.Lock()
	defer log.mu.Unlock()
	n := 0
	for _, l := range log.lines {
		if l.msg == msg {
			n++
		}
	}
	return n
}

func hasLineWithField(log *lineLogger, msg, key string, want any) bool {
	log.mu.Lock()
	defer log.mu.Unlock()
	for _, l := range log.lines {
		if l.msg != msg {
			continue
		}
		for i := 0; i+1 < len(l.fields); i += 2 {
			if l.fields[i] == key && l.fields[i+1] == want {
				return true
			}
		}
	}
	return false
}

func loadOverlayPolicy(t *testing.T, overlayJSON string) (policy.Policy, policy.Source) {
	t.Helper()
	dir := t.TempDir()
	writeOverlayFile(t, dir, "local", overlayJSON)
	pol, src, err := policy.Load(policy.Request{Env: "local", Dirs: []string{dir}})
	if err != nil {
		t.Fatalf("policy.Load: %v", err)
	}
	return pol, src
}

func buildExecTest(t *testing.T, pol policy.Policy, src policy.Source, hosts map[string]config.LLMHostConfig, tickerFn func(time.Duration) readiness.Ticker) (*ResourceBuilder, *Resources, *lineLogger) {
	t.Helper()
	cfg := &config.Config{}
	cfg.LLM.Hosts = hosts
	log := &lineLogger{}
	b := NewResourceBuilder(context.Background(), cfg)
	b.logger = log
	b.newGateTicker = tickerFn
	res, cleanup, err := b.WithPolicy(pol, src).WithExecutors().Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(func() { _ = cleanup() })
	return b, res, log
}

func twoHostOverlay(probeEnabled bool, failuresToPause int, localWarmup, gpuWarmup, matGen, revGen string) string {
	lw, gw := "null", "null"
	if localWarmup != "" {
		lw = fmt.Sprintf("%q", localWarmup)
	}
	if gpuWarmup != "" {
		gw = fmt.Sprintf("%q", gpuWarmup)
	}
	nullCaps := `{"review_answer":null,"judge_pair":null,"check_criterion":null,"extract_ideas":null,"score_relevance":null,"digest_summary":null,"digest_ideas":null,"propose_multiple_choice":null,"propose_multiple_select":null,"propose_true_false":null,"propose_short_answer":null,"propose_open_ended":null,"verify_candidate":null,"prepare_question":null,"generate_assessment":null}`
	return fmt.Sprintf(`{"version":1,"environment":"local","calibrated_by":{"executors.gen_gpu.output_cap_tokens":"sin corrida"},"hosts":{"local":{"warmup":%s,"probe":{"enabled":%t,"interval":"5s","timeout":"1s","failures_to_pause":%d}},"gpu":{"turn_wait_max":null,"warmup":%s,"timeouts_to_service":null,"probe":{"enabled":%t,"interval":"5s","timeout":"1s","failures_to_pause":%d}}},"executors":{"gen_gpu":{"host":"gpu","class":"generate","model":"gemma4:e2b","output_cap_tokens":%s}},"flows":{"material":{"executors":{"generate":%q}},"review":{"executors":{"generate":%q}}}}`,
		lw, probeEnabled, failuresToPause, gw, probeEnabled, failuresToPause, nullCaps, matGen, revGen)
}

func newSimpleOllamaServer(t *testing.T, down *atomic.Bool, onGen func(body string)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			if down != nil && down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if onGen != nil {
			onGen(string(raw))
		}
		if r.URL.Path == "/api/embed" {
			_, _ = w.Write([]byte(`{"embeddings":[[0.1,0.2]]}`))
			return
		}
		var req struct{ Prompt string }
		if json.Unmarshal(raw, &req) == nil && req.Prompt == "" {
			_, _ = w.Write([]byte(`{"model":"m","response":"","done":true,"done_reason":"load","load_duration":1000000,"total_duration":2000000}`))
			return
		}
		_, _ = w.Write([]byte(`{"response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true,"done_reason":"stop"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func replayGoldenCalls(t *testing.T, b *ResourceBuilder) {
	t.Helper()
	mat, _ := b.Lane("material")
	rev, _ := b.Lane("review")
	prep, _ := b.Lane("prep")
	ctx, retry, prev := context.Background(), 0.3, "resumen previo"
	art := materialpipeline.ChunkArtifactsV1{Version: 1, MainIdeas: []string{"idea uno"}, SecondaryIdeas: []string{"idea dos"}, ChunkTopic: "tema"}
	_, _ = mat.Generate.GenerateAssessment(ctx, llm.MaterialInput{Title: "T", Content: "contenido", SubjectHint: "historia"}, llm.GenerationParams{NumQuestions: 3, Language: "es", Difficulty: "media", QuestionTypes: []string{"short_answer"}})
	_, _ = rev.Generate.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer, QuestionText: "¿Capital de Chile?", ExpectedAnswer: "Santiago", StudentAnswer: "santiago", Language: "es"})
	_, _ = rev.Generate.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeOpenEnded, QuestionText: "Explica la fotosíntesis", Rubric: "luz y clorofila", StudentAnswer: "las plantas usan luz", Language: "es", Prep: &llm.ReviewPrep{QuestionIntent: "i", MainIdeas: []string{"luz"}}})
	_, _ = rev.Generate.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer, QuestionText: "q", ExpectedAnswer: "e", StudentAnswer: "s", Temperature: &retry})
	_, _ = prep.Generate.PrepareQuestion(ctx, llm.PrepRequest{QuestionType: llm.QuestionTypeOpenEnded, QuestionText: "q", CorrectAnswer: "c", Explanation: "e", Feedback: "f", Language: "es"})
	_, _ = mat.Generate.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{QuestionText: "q", Expected: "a", Candidate: "b", Language: "es"})
	_, _ = mat.Generate.CheckCriterion(ctx, llm.CriterionCheckRequest{QuestionText: "q", ExpectedAnswer: "e", Criterion: "c", StudentAnswer: "s", ExtractedIdeas: []string{"x"}, Language: "es"})
	_, _ = mat.Generate.ExtractIdeas(ctx, llm.ExtractIdeasRequest{QuestionText: "q", StudentAnswer: "s", Language: "es"})
	_, _ = mat.Generate.ScoreRelevance(ctx, llm.RelevanceRequest{QuestionText: "q", MainIdeas: []string{"a"}, Language: "es"})
	_, _ = mat.Generate.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "texto del trozo", PrevSummary: &prev, Language: "es"})
	_, _ = mat.Generate.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "texto del trozo", Language: "es", Temperature: &retry})
	for _, qt := range llm.ProposeQuestionTypes() {
		for _, temp := range []*float64{nil, &retry} {
			_, _ = mat.Generate.ProposeQuestions(ctx, llm.ProposeQuestionsInput{Artifacts: art, QuestionType: qt, Language: "es", Temperature: temp})
		}
	}
	vr := llm.VerifyCandidateRequest{Ideas: []string{"idea uno", "idea dos"}, Candidate: materialpipeline.CandidatePayloadV1{Version: 1, QuestionType: "multiple_choice", QuestionText: "¿Cuál es la idea uno?", Options: []string{"idea uno", "idea dos", "tema", "otra"}, CorrectAnswer: json.RawMessage(`"idea uno"`)}, Language: "es"}
	for _, temp := range []*float64{nil, &retry} {
		req := vr
		req.Temperature = temp
		_, _ = mat.Generate.VerifyCandidate(ctx, req)
	}
	_, _ = mat.Embed.Embed(ctx, []string{"uno", "dos"})
	_, _ = mat.Generate.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{QuestionText: "q", Expected: "a", Candidate: "b", Language: "es"})
}

func TestHostReopenState_Lifecycle(t *testing.T) {
	var nilState *hostReopenState
	nilState.set(func() {})
	nilState.trigger()
	nilState.stopAndWait()

	state := &hostReopenState{}
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	state.set(func() {
		calls.Add(1)
		close(started)
		<-release
	})
	go state.trigger()
	<-started

	stopped := make(chan struct{})
	go func() { state.stopAndWait(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stopAndWait returned while trigger was still running")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	<-stopped
	state.trigger()
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 trigger call after stop, got %d", got)
	}
}

func TestBuildHostReadiness_ProbeDisabled(t *testing.T) {
	log := &lineLogger{}
	b := NewResourceBuilder(context.Background(), &config.Config{})
	b.logger = log
	rt := &HostRuntime{Name: "local", Turns: inferencecap.New("local", 1, nil), Loaded: ollama.NewLoadedModel().WithLogger(log, "local")}
	reopen, gateCtx := b.buildHostReadiness(policy.Host{Name: "local"}, config.LLMHostConfig{BaseURL: "http://localhost:11434"}.WithDefaults(), rt)
	if reopen != nil || gateCtx != b.ctx || rt.Gate != nil || rt.Probe != nil {
		t.Fatalf("expected nil readiness state when probe disabled")
	}
	if !hasLineWithField(log, "sonda de salud de Ollama apagada", "host", "local") {
		t.Fatalf("expected disabled probe log line for host local")
	}
}

func TestBuildHostReadiness_ProbeEnabledAndReopen(t *testing.T) {
	var down atomic.Bool
	var warmups atomic.Int32
	srv := newSimpleOllamaServer(t, &down, func(string) { warmups.Add(1) })
	ticker := newManualTicker()
	log := &lineLogger{}
	b := NewResourceBuilder(context.Background(), &config.Config{})
	b.logger = log
	b.newGateTicker = func(time.Duration) readiness.Ticker { return ticker }

	loaded := ollama.NewLoadedModel().WithLogger(log, "local")
	turns := inferencecap.New("local", 1, nil)
	rt := &HostRuntime{Name: "local", Turns: turns, Loaded: loaded}
	polHost := policy.Host{Name: "local", Warmup: "gen_main", Probe: policy.Probe{Enabled: true, Interval: time.Second, Timeout: time.Second, FailuresToPause: 2}}
	reopen, gateCtx := b.buildHostReadiness(polHost, config.LLMHostConfig{BaseURL: srv.URL}.WithDefaults(), rt)
	if reopen == nil || rt.Gate == nil || rt.Probe == nil {
		t.Fatalf("expected non-nil reopen, Gate, and Probe")
	}
	p := ollama.New(ollama.Config{BaseURL: srv.URL, Model: "gemma4:e4b", Limiter: turns, Readiness: rt.Gate, Loaded: loaded})
	loaded.RegisterProvider(p, "gen_main")
	b.registerHostReopenWarmup(gateCtx, reopen, "local", "gen_main", p)
	if !hasLineWithField(log, "✅ Sonda de salud de Ollama iniciada", "host", "local") {
		t.Fatalf("missing started probe log line")
	}
	waitForCondition(t, "initial gate open", rt.Gate.IsOpen)
	loaded.Mark("gemma4:e4b")

	down.Store(true)
	ticker.tick()
	ticker.tick()
	waitForCondition(t, "gate paused", func() bool { return !rt.Gate.IsOpen() })
	var rechecked bool
	if _, err := loaded.Ensure(context.Background(), "gemma4:e4b", func(context.Context) error { rechecked = true; return nil }); err != nil || !rechecked {
		t.Fatalf("expected Loaded.Forget on pause (rechecked=%v, err=%v)", rechecked, err)
	}
	loaded.Forget()

	down.Store(false)
	ticker.tick()
	waitForCondition(t, "gate reopened", rt.Gate.IsOpen)
	waitForCondition(t, "reopen warmup logged", func() bool { return countLines(log, "modelo cargado") == 1 })
	line, _ := findLine(log, "modelo cargado")
	fields := fieldMap(t, line.fields)
	if fields["host"] != "local" || fields["executor"] != "gen_main" || fields["previous"] != "" || warmups.Load() != 1 {
		t.Errorf("unexpected reopen warmup fields=%v warmups=%d", fields, warmups.Load())
	}
	if err := b.cleanup(); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}
