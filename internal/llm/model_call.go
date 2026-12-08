package llm

import "time"

// CallKind names what a request to the model was for. The list is closed: it is the
// contract with the per-kind cap of HU-MINT.1 (AR-MINT.2). The four review kinds carry
// the same text as the `op` of the review log line (processor/review_metering.go).
type CallKind string

const (
	CallGenerateAssessment CallKind = "generate_assessment"
	CallReviewAnswer       CallKind = "review_answer"
	CallPrepareQuestion    CallKind = "prepare_question"
	// CallJudgePair is the pair judge of the short answer and also the duplicate judge
	// of the material rail; the harness tells them apart by mode (bank or material).
	CallJudgePair      CallKind = "judge_pair"
	CallCheckCriterion CallKind = "check_criterion"
	CallExtractIdeas   CallKind = "extract_ideas"
	CallScoreRelevance CallKind = "score_relevance"
	CallDigestSummary  CallKind = "digest_summary" // A1 of DigestChunk
	CallDigestIdeas    CallKind = "digest_ideas"   // A2 of DigestChunk
	// The five calls of «preguntar», one per question type (HU-WORKER.5).
	CallProposeMultipleChoice CallKind = "propose_multiple_choice"
	CallProposeMultipleSelect CallKind = "propose_multiple_select"
	CallProposeTrueFalse      CallKind = "propose_true_false"
	CallProposeShortAnswer    CallKind = "propose_short_answer"
	CallProposeOpenEnded      CallKind = "propose_open_ended"
	// The verifier of each consolidated candidate (HU-WORKER.5, D2).
	CallVerifyCandidate CallKind = "verify_candidate"
	CallEmbed           CallKind = "embed"
)

// CallWarmup is the load request the worker sends at startup (AR-MINT.3): it asks
// Ollama to load the model without generating. It stays out of CallKinds, the closed
// list of the calls that do the work: a warmup is not capped per kind.
const CallWarmup CallKind = "warmup"

// CallKinds is the closed list, in the fixed order of every per-kind table.
func CallKinds() []CallKind {
	return []CallKind{
		CallGenerateAssessment, CallReviewAnswer, CallPrepareQuestion, CallJudgePair, CallCheckCriterion,
		CallExtractIdeas, CallScoreRelevance, CallDigestSummary, CallDigestIdeas,
		CallProposeMultipleChoice, CallProposeMultipleSelect, CallProposeTrueFalse, CallProposeShortAnswer, CallProposeOpenEnded,
		CallVerifyCandidate,
		CallEmbed,
	}
}

// Why a request ended without a usable answer. Empty means the answer was decoded.
const (
	CallErrorRepeatLimit = "repeat_limit" // Ollama's 500 "token repeat limit reached"
	CallErrorHTTPStatus  = "http_status"  // any other non-2xx status
	CallErrorTransport   = "transport"    // the request or the body read failed
	CallErrorDecode      = "decode"       // a 2xx whose body is not the expected JSON
)

// ModelCall is the record of ONE request opened against the model: what was asked,
// what the server says it cost, and the client clock. Output is the raw text the model
// gave (empty when none arrived); it holds student text, so it never goes to a log.
type ModelCall struct {
	Kind        CallKind
	Model       string
	Temperature float64
	// Status is the HTTP status; 0 when no response arrived.
	Status    int
	ErrorKind string

	PromptEvalCount int
	// PromptEvalCachedCount is nil when the server did not send it; zero is a value.
	PromptEvalCachedCount *int
	EvalCount             int

	LoadDuration       time.Duration
	PromptEvalDuration time.Duration
	EvalDuration       time.Duration
	TotalDuration      time.Duration
	// Wall is the client clock from the request opening to the body read.
	Wall time.Duration

	DoneReason string
	Output     string
}

// ModelCallObserver receives one record per request opened. It runs inside the
// inference turn, so it must not block: it only stores or writes the record.
type ModelCallObserver func(ModelCall)
