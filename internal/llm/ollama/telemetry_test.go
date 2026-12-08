package ollama

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/inferencecap"
)

// callLog collects what the observer receives; the observer may run on any goroutine.
type callLog struct {
	mu    sync.Mutex
	calls []llm.ModelCall
}

func (c *callLog) observe(mc llm.ModelCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, mc)
}

func (c *callLog) all() []llm.ModelCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]llm.ModelCall(nil), c.calls...)
}

// fullTimingsBody is a non-streaming /api/generate answer with every metric Ollama sends.
const fullTimingsBody = `{"model":"m","response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true,` +
	`"done_reason":"stop","total_duration":2500000000,"load_duration":1200000000,"prompt_eval_count":812,` +
	`"prompt_eval_cached_count":640,"prompt_eval_duration":300000000,"eval_count":42,"eval_duration":900000000}`

func staticServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestGenerate_ReportsOllamaTimings(t *testing.T) {
	srv := staticServer(t, http.StatusOK, fullTimingsBody)
	defer srv.Close()
	log := &callLog{}
	p := New(Config{BaseURL: srv.URL, Model: "gemma-test", Temperature: 0, OnCall: log.observe})
	retry := 0.3

	if _, err := p.ReviewAnswer(context.Background(), llm.ReviewRequest{
		QuestionType: llm.QuestionTypeShortAnswer, Temperature: &retry,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	calls := log.all()
	if len(calls) != 1 {
		t.Fatalf("expected 1 record, got %d", len(calls))
	}
	c := calls[0]
	if c.Kind != llm.CallReviewAnswer || c.Model != "gemma-test" || c.Temperature != 0.3 || c.Status != http.StatusOK {
		t.Errorf("identity fields: %+v", c)
	}
	if c.ErrorKind != "" || c.DoneReason != "stop" {
		t.Errorf("error_kind=%q done_reason=%q", c.ErrorKind, c.DoneReason)
	}
	if c.PromptEvalCount != 812 || c.EvalCount != 42 {
		t.Errorf("tokens: prompt=%d eval=%d", c.PromptEvalCount, c.EvalCount)
	}
	if c.PromptEvalCachedCount == nil || *c.PromptEvalCachedCount != 640 {
		t.Errorf("cached tokens: %v", c.PromptEvalCachedCount)
	}
	if c.LoadDuration != 1200*time.Millisecond || c.PromptEvalDuration != 300*time.Millisecond ||
		c.EvalDuration != 900*time.Millisecond || c.TotalDuration != 2500*time.Millisecond {
		t.Errorf("durations: %+v", c)
	}
	if c.Wall <= 0 {
		t.Errorf("client clock not measured: %v", c.Wall)
	}
	if !strings.Contains(c.Output, `"verdict":"correct"`) {
		t.Errorf("output not carried: %q", c.Output)
	}
}

func TestGenerate_KindPerMethod(t *testing.T) {
	rec := &bytesRecorder{}
	srv := httptest.NewServer(rec.handler(t))
	defer srv.Close()
	log := &callLog{}
	p := New(Config{BaseURL: srv.URL, Model: "m", OnCall: log.observe})
	ctx := context.Background()

	_, _ = p.GenerateAssessment(ctx, llm.MaterialInput{}, llm.GenerationParams{})
	_, _ = p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer})
	_, _ = p.PrepareQuestion(ctx, llm.PrepRequest{})
	_, _ = p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{})
	_, _ = p.CheckCriterion(ctx, llm.CriterionCheckRequest{})
	_, _ = p.ExtractIdeas(ctx, llm.ExtractIdeasRequest{})
	_, _ = p.ScoreRelevance(ctx, llm.RelevanceRequest{})
	_, _ = p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x"})
	for _, qt := range llm.ProposeQuestionTypes() {
		_, _ = p.ProposeQuestions(ctx, llm.ProposeQuestionsInput{QuestionType: qt})
	}
	_, _ = p.VerifyCandidate(ctx, llm.VerifyCandidateRequest{})

	want := []llm.CallKind{
		llm.CallGenerateAssessment, llm.CallReviewAnswer, llm.CallPrepareQuestion, llm.CallJudgePair,
		llm.CallCheckCriterion, llm.CallExtractIdeas, llm.CallScoreRelevance,
		llm.CallDigestSummary, llm.CallDigestIdeas,
		llm.CallProposeMultipleChoice, llm.CallProposeMultipleSelect, llm.CallProposeTrueFalse,
		llm.CallProposeShortAnswer, llm.CallProposeOpenEnded, llm.CallVerifyCandidate,
	}
	calls := log.all()
	if len(calls) != len(want) {
		t.Fatalf("expected %d records, got %d", len(want), len(calls))
	}
	for i, k := range want {
		if calls[i].Kind != k {
			t.Errorf("record %d: kind %q, want %q", i, calls[i].Kind, k)
		}
	}
}

func TestGenerate_LengthCutKeepsTextAndBehaviour(t *testing.T) {
	half := `{"model":"m","response":"{\"version\":1,\"main_ideas\":[\"una idea a med","done":true,"done_reason":"length",` +
		`"prompt_eval_count":100,"eval_count":512,"eval_duration":4000000000,"total_duration":4200000000}`
	srv := staticServer(t, http.StatusOK, half)
	defer srv.Close()
	log := &callLog{}
	withObserver := New(Config{BaseURL: srv.URL, Model: "m", OnCall: log.observe})
	withoutObserver := New(Config{BaseURL: srv.URL, Model: "m"})

	_, errWith := withObserver.ProposeQuestions(context.Background(), llm.ProposeQuestionsInput{QuestionType: "true_false"})
	_, errWithout := withoutObserver.ProposeQuestions(context.Background(), llm.ProposeQuestionsInput{QuestionType: "true_false"})
	if errWith == nil || errWithout == nil {
		t.Fatalf("a cut JSON must fail: with=%v without=%v", errWith, errWithout)
	}
	if errWith.Error() != errWithout.Error() || !errors.Is(errWith, llm.ErrLLMQuality) {
		t.Errorf("the error changed with the observer: %v vs %v", errWith, errWithout)
	}
	calls := log.all()
	if len(calls) != 1 {
		t.Fatalf("expected 1 record, got %d", len(calls))
	}
	c := calls[0]
	if c.DoneReason != "length" || c.EvalCount != 512 || c.ErrorKind != "" {
		t.Errorf("record: %+v", c)
	}
	if !strings.Contains(c.Output, "una idea a med") {
		t.Errorf("the cut text must be in the record: %q", c.Output)
	}
}

func TestGenerate_RepeatLimitHasNoText(t *testing.T) {
	srv := staticServer(t, http.StatusInternalServerError, `{"error":"token repeat limit reached"}`)
	defer srv.Close()
	log := &callLog{}
	p := New(Config{BaseURL: srv.URL, Model: "m", OnCall: log.observe})

	_, err := p.DigestChunk(context.Background(), llm.DigestChunkInput{ChunkText: "x"})
	if !errors.Is(err, ErrRepeatLimit) {
		t.Fatalf("expected ErrRepeatLimit, got %v", err)
	}
	calls := log.all()
	if len(calls) != 1 {
		t.Fatalf("expected 1 record, got %d", len(calls))
	}
	c := calls[0]
	if c.Kind != llm.CallDigestSummary || c.Status != http.StatusInternalServerError || c.ErrorKind != llm.CallErrorRepeatLimit {
		t.Errorf("record: %+v", c)
	}
	if c.Output != "" || c.EvalCount != 0 || c.PromptEvalCount != 0 || c.DoneReason != "" {
		t.Errorf("a repeat-limit 500 carries no text nor tokens: %+v", c)
	}
}

func TestGenerate_StatusAndTransportErrorsReported(t *testing.T) {
	unavailable := staticServer(t, http.StatusServiceUnavailable, "busy")
	defer unavailable.Close()
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("no hijacker")
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer cut.Close()

	for _, tc := range []struct {
		name, url  string
		wantStatus int
		wantKind   string
		wantErr    string
	}{
		{"503", unavailable.URL, http.StatusServiceUnavailable, llm.CallErrorHTTPStatus, "ollama returned status 503: busy"},
		{"cut", cut.URL, 0, llm.CallErrorTransport, "ollama request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &callLog{}
			p := New(Config{BaseURL: tc.url, Model: "m", OnCall: log.observe})
			_, err := p.ExtractIdeas(context.Background(), llm.ExtractIdeasRequest{})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || errors.Is(err, llm.ErrLLMQuality) {
				t.Fatalf("error changed: %v", err)
			}
			calls := log.all()
			if len(calls) != 1 {
				t.Fatalf("expected 1 record, got %d", len(calls))
			}
			if calls[0].Status != tc.wantStatus || calls[0].ErrorKind != tc.wantKind || calls[0].Kind != llm.CallExtractIdeas {
				t.Errorf("record: %+v", calls[0])
			}
		})
	}
}

func TestGenerate_CancelledInQueueNotReported(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(fullTimingsBody))
	}))
	defer srv.Close()
	limiter := inferencecap.New("local", 1, nil)
	release, err := limiter.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	log := &callLog{}
	p := New(Config{BaseURL: srv.URL, Model: "m", Limiter: limiter, OnCall: log.observe})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := p.ReviewAnswer(ctx, llm.ReviewRequest{}); err == nil {
		t.Fatal("expected the wait to be cancelled")
	}
	if n := len(log.all()); n != 0 {
		t.Errorf("a call cancelled in the queue opened no request: %d records", n)
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("expected 0 requests, got %d", n)
	}
}

func TestGenerate_NilObserverAndMissingFields(t *testing.T) {
	srv := staticServer(t, http.StatusOK, `{"response":"{\"verdict\":\"correct\",\"score\":1,\"feedback\":\"ok\"}","done":true}`)
	defer srv.Close()

	if _, err := New(Config{BaseURL: srv.URL, Model: "m"}).CheckCriterion(context.Background(), llm.CriterionCheckRequest{}); err != nil {
		t.Fatalf("without observer: %v", err)
	}
	log := &callLog{}
	p := New(Config{BaseURL: srv.URL, Model: "m", OnCall: log.observe})
	if _, err := p.CheckCriterion(context.Background(), llm.CriterionCheckRequest{}); err != nil {
		t.Fatalf("with observer: %v", err)
	}
	calls := log.all()
	if len(calls) != 1 {
		t.Fatalf("expected 1 record, got %d", len(calls))
	}
	c := calls[0]
	if c.PromptEvalCachedCount != nil {
		t.Errorf("an absent cached count must stay absent: %v", *c.PromptEvalCachedCount)
	}
	if c.PromptEvalCount != 0 || c.EvalCount != 0 || c.TotalDuration != 0 || c.DoneReason != "" || c.ErrorKind != "" {
		t.Errorf("missing fields must be zero: %+v", c)
	}
}
