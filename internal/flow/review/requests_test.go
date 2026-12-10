package review

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// The capture of CA-WORKER.4 (minor 7 of HU-WORKER.2): what the review asks the provider,
// call by call, with the temperature of each retry. It was recorded with the processor of
// dev before the flow existed; the flow must ask exactly the same.
var updateReviewRequests = flag.Bool("update-review-requests", false, "rewrite testdata/review_requests.golden.json")

const reviewRequestsGolden = "testdata/review_requests.golden.json"

// capturedCall is one request the provider received.
type capturedCall struct {
	Op      string          `json:"op"`
	Request json.RawMessage `json:"request"`
}

// scriptedReply is what the capturing provider answers to one call.
type scriptedReply struct {
	verdict  llm.Verdict
	score    float64
	feedback string
	raw      string
	ideas    []string
	err      error
}

// capturingProvider records every review call in order and answers from a script per op.
// The script's last reply repeats once it runs out.
type capturingProvider struct {
	mu     sync.Mutex
	script map[string][]scriptedReply
	used   map[string]int
	calls  []capturedCall
}

func newCapturingProvider(script map[string][]scriptedReply) *capturingProvider {
	return &capturingProvider{script: script, used: map[string]int{}}
}

func (p *capturingProvider) record(op string, req any) scriptedReply {
	p.mu.Lock()
	defer p.mu.Unlock()
	body, err := json.Marshal(req)
	if err != nil {
		body, _ = json.Marshal(fmt.Sprintf("marshal %s request: %v", op, err))
	}
	p.calls = append(p.calls, capturedCall{Op: op, Request: body})
	replies := p.script[op]
	if len(replies) == 0 {
		return scriptedReply{err: fmt.Errorf("no scripted reply for %s", op)}
	}
	i := p.used[op]
	if i >= len(replies) {
		i = len(replies) - 1
	}
	p.used[op]++
	return replies[i]
}

func (r scriptedReply) result() (llm.ReviewResult, error) {
	if r.err != nil {
		return llm.ReviewResult{}, r.err
	}
	res := llm.ReviewResult{Verdict: r.verdict, Score: r.score, Feedback: r.feedback}
	if r.raw != "" {
		res.Raw = json.RawMessage(r.raw)
	}
	return res, nil
}

func (p *capturingProvider) ReviewAnswer(_ context.Context, req llm.ReviewRequest) (llm.ReviewResult, error) {
	return p.record("review_answer", req).result()
}

func (p *capturingProvider) JudgePairEquivalence(_ context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	return p.record("judge_pair", req).result()
}

func (p *capturingProvider) CheckCriterion(_ context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	return p.record("check_criterion", req).result()
}

func (p *capturingProvider) ExtractIdeas(_ context.Context, req llm.ExtractIdeasRequest) ([]string, error) {
	r := p.record("extract_ideas", req)
	return r.ideas, r.err
}

func (p *capturingProvider) GenerateAssessment(context.Context, llm.MaterialInput, llm.GenerationParams) (json.RawMessage, error) {
	return nil, errors.New("not used by the review")
}

func (p *capturingProvider) PrepareQuestion(context.Context, llm.PrepRequest) (json.RawMessage, error) {
	return nil, errors.New("not used by the review")
}

func (p *capturingProvider) DigestChunk(context.Context, llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
	return nil, errors.New("not used by the review")
}

func (p *capturingProvider) ProposeQuestions(context.Context, llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
	return nil, errors.New("not used by the review")
}

func (p *capturingProvider) VerifyCandidate(context.Context, llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
	return "", errors.New("not used by the review")
}

func (p *capturingProvider) Name() string { return "capture" }

var (
	validOpen      = scriptedReply{verdict: llm.VerdictPartial, score: 0.5, feedback: "parcial", raw: `{"feedback":"parcial","score":0.5,"verdict":"partial"}`}
	validShort     = scriptedReply{verdict: llm.VerdictCorrect, score: 1, feedback: "bien", raw: `{"feedback":"bien","score":1,"verdict":"correct"}`}
	invalidVerdict = scriptedReply{raw: `{}`}
	validPair      = scriptedReply{verdict: llm.VerdictCorrect, score: 1, feedback: "mismo", raw: `{"feedback":"mismo","score":1,"verdict":"correct"}`}
	validCriterion = scriptedReply{verdict: llm.VerdictCorrect, raw: `{"verdict":"correct"}`}
	noCriterion    = scriptedReply{verdict: llm.VerdictIncorrect, raw: `{"verdict":"incorrect"}`}
	invalidCrit    = scriptedReply{raw: `{"verdict":"maybe"}`}
)

const (
	captureListPrep = `{"version":1,"question_type":"short_answer","content_kind":"list",` +
		`"items":["ecuador","venezuela","colombia"],"items_verbatim":["Ecuador","Venezuela","Colombia"]}`
	captureTermPrep = `{"version":1,"question_type":"short_answer","content_kind":"term",` +
		`"items":["lima"],"items_verbatim":["Lima"]}`
	captureCriteriaPrep = `{"version":1,"question_type":"open_ended","question_intent":"medir algo",` +
		`"main_ideas":["idea"],"criteria":["menciona el sol","menciona el agua"]}`
	captureIdeasPrep = `{"version":1,"question_type":"open_ended","question_intent":"medir algo",` +
		`"main_ideas":["idea principal"],"secondary_ideas":["idea menor"],"valid_variants":["otra forma"]}`
	captureAnswerSpec = `{"version":1,"alternatives":[{"text":"Ciudad de los Reyes"}],"rules":{"accents":true}}`
)

func captureAnswer(id, questionType, student, prep, spec string) m2m.PendingAnswer {
	ans := m2m.PendingAnswer{
		AnswerID:       id,
		QuestionID:     "q-" + id,
		QuestionType:   questionType,
		QuestionText:   "¿Pregunta " + id + "?",
		Rubric:         "rúbrica " + id,
		ExpectedAnswer: "esperada " + id,
		StudentAnswer:  student,
		Points:         4,
	}
	if prep != "" {
		ans.LLMPrep = json.RawMessage(prep)
	}
	if spec != "" {
		ans.AnswerSpec = json.RawMessage(spec)
	}
	return ans
}

type captureScenario struct {
	name   string
	answer m2m.PendingAnswer
	script map[string][]scriptedReply
}

// captureScenarios cover every lane, each retry and each exhaustion of the review.
func captureScenarios() []captureScenario {
	return []captureScenario{
		{"global_open", captureAnswer("a1", llm.QuestionTypeOpenEnded, "el agua se evapora", "", ""),
			map[string][]scriptedReply{"review_answer": {validOpen}}},
		{"global_open_retry", captureAnswer("a2", llm.QuestionTypeOpenEnded, "el agua sube", "", ""),
			map[string][]scriptedReply{"review_answer": {invalidVerdict, validOpen}}},
		{"global_open_exhausted", captureAnswer("a3", llm.QuestionTypeOpenEnded, "no sé", "", ""),
			map[string][]scriptedReply{"review_answer": {invalidVerdict}}},
		{"global_open_prep", captureAnswer("a4", llm.QuestionTypeOpenEnded, "la idea", captureIdeasPrep, ""),
			map[string][]scriptedReply{"review_answer": {validOpen}}},
		{"global_short_term_spec", captureAnswer("a5", llm.QuestionTypeShortAnswer, "Lima", captureTermPrep, captureAnswerSpec),
			map[string][]scriptedReply{"review_answer": {invalidVerdict, validShort}}},
		{"list_pairs", captureAnswer("a6", llm.QuestionTypeShortAnswer, "Venezuela, Quito y Bogotá", captureListPrep, ""),
			map[string][]scriptedReply{"judge_pair": {invalidVerdict, validPair}}},
		{"list_pair_exhausted", captureAnswer("a7", llm.QuestionTypeShortAnswer, "Venezuela y Quito", captureListPrep, ""),
			map[string][]scriptedReply{"judge_pair": {invalidVerdict}}},
		{"criteria", captureAnswer("a8", llm.QuestionTypeOpenEnded, "el sol calienta el agua", captureCriteriaPrep, ""),
			map[string][]scriptedReply{
				"extract_ideas":   {{ideas: []string{"el sol calienta", "el agua"}}},
				"check_criterion": {invalidCrit, validCriterion, noCriterion},
			}},
		{"criteria_ideas_fail", captureAnswer("a9", llm.QuestionTypeOpenEnded, "el sol", captureCriteriaPrep, ""),
			map[string][]scriptedReply{
				"extract_ideas":   {{err: fmt.Errorf("%w: ideas no parseables", llm.ErrLLMQuality)}},
				"check_criterion": {validCriterion},
			}},
		{"criteria_exhausted", captureAnswer("a10", llm.QuestionTypeOpenEnded, "el sol", captureCriteriaPrep, ""),
			map[string][]scriptedReply{
				"extract_ideas":   {{ideas: []string{"el sol"}}},
				"check_criterion": {validCriterion, invalidCrit},
			}},
		{"blank", captureAnswer("a11", llm.QuestionTypeOpenEnded, " ... ", "", ""),
			map[string][]scriptedReply{}},
	}
}

func TestReviewRequests_MatchCapture(t *testing.T) {
	got := map[string][]capturedCall{}
	for _, sc := range captureScenarios() {
		p := newCapturingProvider(sc.script)
		driveCaptureLane(t, p, sc.answer)
		calls := p.calls
		if calls == nil {
			calls = []capturedCall{}
		}
		got[sc.name] = calls
	}
	body, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, '\n')
	path := filepath.Clean(reviewRequestsGolden)
	if *updateReviewRequests {
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("leyendo la captura: %v", err)
	}
	if string(want) != string(body) {
		t.Fatalf("lo pedido al proveedor cambió respecto de la captura:\n%s", body)
	}
}

// driveCaptureLane runs one answer through the review flow's lane, with the steps of the
// engine and the policy's rows (it was the processor's lane when the capture was taken).
func driveCaptureLane(t *testing.T, p *capturingProvider, ans m2m.PendingAnswer) {
	t.Helper()
	ex := Executor{Mode: "local", Provider: p, Cause: ollama.NewTranslator(nil, nil)}
	_, _ = ReviewAnswerLane(context.Background(), newTestEngine(t, newFakeClock()), ex, ans, captureLogger{})
}

type captureLogger struct{}

func (captureLogger) Debug(string, ...any)      {}
func (captureLogger) Info(string, ...any)       {}
func (captureLogger) Warn(string, ...any)       {}
func (captureLogger) Error(string, ...any)      {}
func (captureLogger) Fatal(string, ...any)      {}
func (captureLogger) Sync() error               { return nil }
func (captureLogger) With(...any) logger.Logger { return captureLogger{} }
