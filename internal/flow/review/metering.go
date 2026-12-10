package review

import (
	"context"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// Review metering (HU-IA.2): how many model calls an answer cost, how long each took and
// which common fields the verdict line and the failure line carry. Each answer wraps its
// provider in its own meteredProvider.

// The model operations in a review: the value of the `op` field of the per-call line.
// They match the engine steps that perform them.
const (
	llmOpReviewAnswer   = string(StepReviewAnswer)
	llmOpJudgePair      = string(StepJudgePair)
	llmOpCheckCriterion = string(StepCheckCriterion)
	llmOpExtractIdeas   = string(StepExtractIdeas)
)

// meteredProvider wraps an LLMProvider for ONE answer: it counts each call of the four
// review methods (including failed calls and the engine's retries) and leaves one DEBUG
// line per call. The calls of one answer do not run in parallel.
type meteredProvider struct {
	llm.LLMProvider
	log      logger.Logger
	answerID string
	calls    int
}

func newMeteredProvider(inner llm.LLMProvider, log logger.Logger, answerID string) *meteredProvider {
	return &meteredProvider{LLMProvider: inner, log: log, answerID: answerID}
}

// observe counts a call and leaves its line. ok says whether the provider answered
// without error; whether the output meets its schema is decided afterwards by the step.
func (m *meteredProvider) observe(op string, start time.Time, err error) {
	m.calls++
	m.log.Debug("llamada al modelo en revisión",
		"answer_id", m.answerID, "op", op,
		"duration_ms", time.Since(start).Milliseconds(), "ok", err == nil)
}

func (m *meteredProvider) ReviewAnswer(ctx context.Context, req llm.ReviewRequest) (llm.ReviewResult, error) {
	start := time.Now()
	res, err := m.LLMProvider.ReviewAnswer(ctx, req)
	m.observe(llmOpReviewAnswer, start, err)
	return res, err
}

func (m *meteredProvider) JudgePairEquivalence(ctx context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	start := time.Now()
	res, err := m.LLMProvider.JudgePairEquivalence(ctx, req)
	m.observe(llmOpJudgePair, start, err)
	return res, err
}

func (m *meteredProvider) CheckCriterion(ctx context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	start := time.Now()
	res, err := m.LLMProvider.CheckCriterion(ctx, req)
	m.observe(llmOpCheckCriterion, start, err)
	return res, err
}

func (m *meteredProvider) ExtractIdeas(ctx context.Context, req llm.ExtractIdeasRequest) ([]string, error) {
	start := time.Now()
	ideas, err := m.LLMProvider.ExtractIdeas(ctx, req)
	m.observe(llmOpExtractIdeas, start, err)
	return ideas, err
}

// reviewLogFields builds the fields shared by the verdict line and the mark line: lane,
// model calls, duration and, if the idea extraction did not contribute, how it ended. The
// provider is named only if there was any call.
func reviewLogFields(lane ReviewLaneResult, providerName string) []any {
	fields := []any{
		"lane", string(lane.Lane),
		"llm_calls", lane.LLMCalls,
		"duration_ms", lane.Duration.Milliseconds(),
	}
	if lane.Result.Ideas != "" && lane.Result.Ideas != llm.IdeasUsed {
		fields = append(fields, "ideas", string(lane.Result.Ideas))
	}
	if lane.LLMCalls > 0 {
		fields = append(fields, "provider", providerName)
	}
	return fields
}
