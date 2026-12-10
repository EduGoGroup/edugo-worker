package prep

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
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// The capture of CA-WORKER.4 (minor 4 of HU-WORKER.3): what the preparation asks the
// provider, call by call, with the temperature of each retry. It was recorded with the
// processor of dev before the flow existed; the flow must ask exactly the same.
var updatePrepRequests = flag.Bool("update-prep-requests", false, "rewrite testdata/prep_requests.golden.json")

const prepRequestsGolden = "testdata/prep_requests.golden.json"

// capturedCall is one request the provider received.
type capturedCall struct {
	Op      string          `json:"op"`
	Request json.RawMessage `json:"request"`
}

// prepReply is what the capturing provider answers to one PrepareQuestion call.
type prepReply struct {
	raw string
	err error
}

// capturingProvider records every PrepareQuestion call in order and answers from a
// script. The script's last reply repeats once it runs out.
type capturingProvider struct {
	mu     sync.Mutex
	script []prepReply
	calls  []capturedCall
}

func (p *capturingProvider) PrepareQuestion(_ context.Context, req llm.PrepRequest) (json.RawMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	body, err := json.Marshal(req)
	if err != nil {
		body, _ = json.Marshal(fmt.Sprintf("marshal prepare_question request: %v", err))
	}
	i := len(p.calls)
	p.calls = append(p.calls, capturedCall{Op: "prepare_question", Request: body})
	if len(p.script) == 0 {
		return nil, errors.New("no scripted reply for prepare_question")
	}
	if i >= len(p.script) {
		i = len(p.script) - 1
	}
	if r := p.script[i]; r.err != nil {
		return nil, r.err
	} else {
		return json.RawMessage(r.raw), nil
	}
}

func (p *capturingProvider) GenerateAssessment(context.Context, llm.MaterialInput, llm.GenerationParams) (json.RawMessage, error) {
	return nil, errors.New("not used by the preparation")
}

func (p *capturingProvider) ReviewAnswer(context.Context, llm.ReviewRequest) (llm.ReviewResult, error) {
	return llm.ReviewResult{}, errors.New("not used by the preparation")
}

func (p *capturingProvider) JudgePairEquivalence(context.Context, llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	return llm.ReviewResult{}, errors.New("not used by the preparation")
}

func (p *capturingProvider) CheckCriterion(context.Context, llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	return llm.ReviewResult{}, errors.New("not used by the preparation")
}

func (p *capturingProvider) ExtractIdeas(context.Context, llm.ExtractIdeasRequest) ([]string, error) {
	return nil, errors.New("not used by the preparation")
}

func (p *capturingProvider) DigestChunk(context.Context, llm.DigestChunkInput) (*llm.DigestChunkResult, error) {
	return nil, errors.New("not used by the preparation")
}

func (p *capturingProvider) ProposeQuestions(context.Context, llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error) {
	return nil, errors.New("not used by the preparation")
}

func (p *capturingProvider) VerifyCandidate(context.Context, llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
	return "", errors.New("not used by the preparation")
}

func (p *capturingProvider) Name() string { return "capture" }

const (
	validShortPrep = `{"version":1,"question_type":"short_answer","content_kind":"list",` +
		`"items":["ecuador","venezuela","colombia"],"items_verbatim":["Ecuador","Venezuela","Colombia"]}`
	validOpenPrep = `{"version":1,"question_type":"open_ended","question_intent":"medir algo",` +
		`"main_ideas":["idea principal"],"secondary_ideas":["idea menor"],"valid_variants":["otra forma"]}`
	// invalidPrep is a JSON object that does not meet llm_prep v1.
	invalidPrep = `{"version":1,"question_type":"open_ended"}`
)

var errCaptureQuality = fmt.Errorf("%w: bucle de repetición", llm.ErrLLMQuality)

func strPtr(s string) *string { return &s }

func captureSource(id, questionType string) m2m.PrepSourceResponse {
	return m2m.PrepSourceResponse{
		QuestionID:    id,
		AssessmentID:  "assessment-1",
		SchoolID:      "school-1",
		QuestionType:  questionType,
		QuestionText:  "¿Pregunta " + id + "?",
		SourceHash:    "hash-" + id,
		LLMPrepStatus: "pending",
	}
}

type captureScenario struct {
	name   string
	mode   string
	source m2m.PrepSourceResponse
	script []prepReply
}

// captureScenarios cover both question types, the optional fields, each retry and each
// exhaustion whose sequence of calls the flow must keep.
func captureScenarios() []captureScenario {
	shortFull := captureSource("q1", llm.QuestionTypeShortAnswer)
	shortFull.CorrectAnswer = strPtr("Ecuador, Venezuela y Colombia")
	shortFull.Explanation = strPtr("los tres países de la Gran Colombia")

	openBare := captureSource("q2", llm.QuestionTypeOpenEnded)

	openFeedback := captureSource("q3", llm.QuestionTypeOpenEnded)
	openFeedback.CorrectAnswer = strPtr("la luz se convierte en energía química")
	openFeedback.Explanation = strPtr("rúbrica: menciona la luz y la clorofila")
	openFeedback.LLMPrepFeedback = strPtr("faltó el criterio de la clorofila")

	retried := captureSource("q4", llm.QuestionTypeOpenEnded)
	exhausted := captureSource("q5", llm.QuestionTypeShortAnswer)
	exhausted.CorrectAnswer = strPtr("Lima")
	qualityTwice := captureSource("q6", llm.QuestionTypeOpenEnded)
	qualityThenValid := captureSource("q7", llm.QuestionTypeShortAnswer)
	qualityThenValid.CorrectAnswer = strPtr("Quito")
	ready := captureSource("q8", llm.QuestionTypeOpenEnded)
	ready.LLMPrepStatus = m2m.PrepStatusReady
	failedBefore := captureSource("q9", llm.QuestionTypeOpenEnded)
	failedBefore.LLMPrepStatus = m2m.PrepStatusFailed
	off := captureSource("q10", llm.QuestionTypeOpenEnded)

	local := schoolsettings.ReviewModeLocal
	return []captureScenario{
		{"short_valid", local, shortFull, []prepReply{{raw: validShortPrep}}},
		{"open_valid_bare", local, openBare, []prepReply{{raw: validOpenPrep}}},
		{"open_valid_feedback", local, openFeedback, []prepReply{{raw: validOpenPrep}}},
		{"invalid_then_valid", local, retried, []prepReply{{raw: invalidPrep}, {raw: validOpenPrep}}},
		{"invalid_exhausted", local, exhausted, []prepReply{{raw: invalidPrep}}},
		{"quality_exhausted", local, qualityTwice, []prepReply{{err: errCaptureQuality}}},
		{"quality_then_valid", local, qualityThenValid, []prepReply{{err: errCaptureQuality}, {raw: validShortPrep}}},
		{"already_ready", local, ready, []prepReply{{raw: validOpenPrep}}},
		{"failed_runs_again", local, failedBefore, []prepReply{{raw: validOpenPrep}}},
		{"review_off", schoolsettings.ReviewModeOff, off, []prepReply{{raw: validOpenPrep}}},
	}
}

func TestPrepRequests_MatchCapture(t *testing.T) {
	got := map[string][]capturedCall{}
	for _, sc := range captureScenarios() {
		p := &capturingProvider{script: sc.script}
		driveCapture(t, p, sc)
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
	path := filepath.Clean(prepRequestsGolden)
	if *updatePrepRequests {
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

// captureLearning serves one source and accepts every write.
type captureLearning struct {
	source m2m.PrepSourceResponse
}

func (l captureLearning) GetPrepSource(context.Context, string) (m2m.PrepSourceResponse, error) {
	return l.source, nil
}

func (l captureLearning) SavePrep(context.Context, string, m2m.SavePrepRequest) error { return nil }

func (l captureLearning) SetPrepOutcome(_ context.Context, id string, req m2m.SetPrepStatusRequest) (m2m.SetPrepStatusResponse, error) {
	return m2m.SetPrepStatusResponse{QuestionID: id, Status: req.Status, Applied: true}, nil
}

// captureSettings answers the school's review mode.
type captureSettings struct {
	mode string
}

func (s captureSettings) GetSettings(context.Context, string) (m2m.SchoolSettings, error) {
	return m2m.SchoolSettings{SchoolID: "school-1", Settings: []m2m.ResolvedSetting{
		{Key: schoolsettings.KeyReviewMode, Value: s.mode, Source: "school"},
	}}, nil
}

func captureEvent(t *testing.T, questionID string) []byte {
	t.Helper()
	evt := events.QuestionPrepRequestedEvent{EventType: events.EventTypeQuestionPrepRequested}
	evt.Payload.QuestionID = questionID
	evt.Payload.AssessmentID = "assessment-1"
	evt.Payload.Reason = "created"
	b, err := json.Marshal(evt)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// driveCapture runs one scenario through the preparation processor of dev: the capture is
// recorded with it, before the flow exists.
func driveCapture(t *testing.T, p *capturingProvider, sc captureScenario) {
	t.Helper()
	proc := processor.NewQuestionPrepProcessor(captureSettings{mode: sc.mode}, captureLearning{source: sc.source},
		map[string]llm.LLMProvider{schoolsettings.ReviewModeLocal: p}, captureLogger{})
	_ = proc.Process(context.Background(), captureEvent(t, sc.source.QuestionID))
}

type captureLogger struct{}

func (captureLogger) Debug(string, ...any)      {}
func (captureLogger) Info(string, ...any)       {}
func (captureLogger) Warn(string, ...any)       {}
func (captureLogger) Error(string, ...any)      {}
func (captureLogger) Fatal(string, ...any)      {}
func (captureLogger) Sync() error               { return nil }
func (captureLogger) With(...any) logger.Logger { return captureLogger{} }
