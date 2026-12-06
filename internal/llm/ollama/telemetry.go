package ollama

import (
	"net/http"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// generateMetrics are the timings and counts Ollama returns with a non-streaming
// /api/generate answer (api/types.go, Metrics). Durations come in nanoseconds;
// prompt_eval_duration only counts what did not come from the prefix cache.
type generateMetrics struct {
	TotalDuration         int64  `json:"total_duration"`
	LoadDuration          int64  `json:"load_duration"`
	PromptEvalCount       int    `json:"prompt_eval_count"`
	PromptEvalCachedCount *int   `json:"prompt_eval_cached_count"`
	PromptEvalDuration    int64  `json:"prompt_eval_duration"`
	EvalCount             int    `json:"eval_count"`
	EvalDuration          int64  `json:"eval_duration"`
	DoneReason            string `json:"done_reason"`
}

// embedMetrics are what /api/embed returns besides the vectors.
type embedMetrics struct {
	TotalDuration   int64 `json:"total_duration"`
	LoadDuration    int64 `json:"load_duration"`
	PromptEvalCount int   `json:"prompt_eval_count"`
}

// callTrace builds the record of one opened request while it runs: the request side is
// set before it opens, the answer side as it arrives. emit hands it to the observer.
type callTrace struct {
	call  llm.ModelCall
	start time.Time
}

func newCallTrace(kind llm.CallKind, model string, temperature float64) *callTrace {
	return &callTrace{call: llm.ModelCall{Kind: kind, Model: model, Temperature: temperature}, start: time.Now()}
}

// failed marks a request that ended without a decoded answer; kind says why
// (llm.CallError*). The status is 0 when no response arrived.
func (t *callTrace) failed(status int, kind string) {
	t.call.Status = status
	t.call.ErrorKind = kind
}

// statusErrorKind classifies a non-2xx answer by its status and body.
func statusErrorKind(status int, body string) string {
	if status == http.StatusInternalServerError && strings.Contains(body, repeatLimitBody) {
		return llm.CallErrorRepeatLimit
	}
	return llm.CallErrorHTTPStatus
}

// answered fills the record from a decoded /api/generate answer.
func (t *callTrace) answered(status int, gr generateResponse) {
	t.call.Status = status
	m := gr.generateMetrics
	t.call.PromptEvalCount = m.PromptEvalCount
	t.call.PromptEvalCachedCount = m.PromptEvalCachedCount
	t.call.EvalCount = m.EvalCount
	t.call.LoadDuration = time.Duration(m.LoadDuration)
	t.call.PromptEvalDuration = time.Duration(m.PromptEvalDuration)
	t.call.EvalDuration = time.Duration(m.EvalDuration)
	t.call.TotalDuration = time.Duration(m.TotalDuration)
	t.call.DoneReason = m.DoneReason
	t.call.Output = gr.Response
}

// embedded fills the record from a decoded /api/embed answer.
func (t *callTrace) embedded(status int, m embedMetrics) {
	t.call.Status = status
	t.call.PromptEvalCount = m.PromptEvalCount
	t.call.LoadDuration = time.Duration(m.LoadDuration)
	t.call.TotalDuration = time.Duration(m.TotalDuration)
}

// emit stops the client clock and hands the record to the observer (nil: nothing).
func (t *callTrace) emit(observer llm.ModelCallObserver) llm.ModelCall {
	t.call.Wall = time.Since(t.start)
	if observer != nil {
		observer(t.call)
	}
	return t.call
}
