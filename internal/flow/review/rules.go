package review

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/questionprep"
)

// The review rules that do not depend on the model (HU-INF.5): the blank answer, where
// the number comes from in the global lanes, the cap on the feedback and the reading of
// the prep and of the answer_spec. They come from review_rules.go and
// attempt_review_processor.go without changing what is asked for.

// blankAnswerFeedback is the fixed feedback for a blank answer (decision 4).
const blankAnswerFeedback = "Respuesta en blanco."

// maxFeedbackRunes is the cap on the feedback proposed to the teacher (decision 8). It is
// cut in Go: the paid provider's schema does not allow a maximum length.
const maxFeedbackRunes = 600

// verdictFraction is the fraction of the score that a verdict is worth in the global
// lanes: correct, all of it; partial, half; incorrect, none (P8).
func verdictFraction(v llm.Verdict) float64 {
	switch v {
	case llm.VerdictCorrect:
		return 1
	case llm.VerdictPartial:
		return 0.5
	default:
		return 0
	}
}

// isBlankAnswer says whether the student's answer is blank: with whitespace stripped, it
// has no letter and no number at all («», «   », «.», «...», «-», «?»). «no sé» ("I don't
// know") is not blank. If the reference has no letters or numbers either (an expected
// answer that is a symbol), the rule does not apply (decision 3).
func isBlankAnswer(student, reference string) bool {
	return !hasLetterOrDigit(student) && hasLetterOrDigit(reference)
}

// referenceAnswer is what is checked against to decide whether an answer is blank: the
// expected answer or, for a long one without an expected answer, its rubric.
func referenceAnswer(ans m2m.PendingAnswer) string {
	if strings.TrimSpace(ans.ExpectedAnswer) != "" {
		return ans.ExpectedAnswer
	}
	return ans.Rubric
}

// hasLetterOrDigit says whether s has any letter or any number. It counts any Unicode
// number (unicode.IsNumber): «½», «²» or «Ⅳ» are an answer, not a blank.
func hasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

// capFeedback cuts the feedback down to maxFeedbackRunes characters.
func capFeedback(s string) string {
	runes := []rune(s)
	if len(runes) <= maxFeedbackRunes {
		return s
	}
	return string(runes[:maxFeedbackRunes])
}

// scaledPoints scales the Score (fraction 0..1) to the question's points and rounds it to
// 2 decimals. The Score is clamped to [0,1] in case the model returns an out-of-range value.
func scaledPoints(score, questionPoints float64) float64 {
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return math.Round(score*questionPoints*100) / 100
}

// validateVerdict checks that the verdict is one of those acceptable for the question
// type: short_answer is binary; open_ended (or empty) also admits partial. The model steps
// already revalidate; this covers the lanes that derive the verdict in Go.
func validateVerdict(questionType string, v llm.Verdict) error {
	switch questionType {
	case llm.QuestionTypeShortAnswer:
		if v == llm.VerdictCorrect || v == llm.VerdictIncorrect {
			return nil
		}
	default:
		if v == llm.VerdictCorrect || v == llm.VerdictPartial || v == llm.VerdictIncorrect {
			return nil
		}
	}
	return fmt.Errorf("%w: veredicto %q no es válido para question_type %q", llm.ErrInvalidOutput, v, questionType)
}

// answerSpecWire is the shape of the answer_spec that learning serves (contract v1, ADR 0049).
type answerSpecWire struct {
	Version      int `json:"version"`
	Alternatives []struct {
		Text string `json:"text"`
	} `json:"alternatives"`
	Rules map[string]bool `json:"rules"`
}

// parseAnswerSpec translates an answer's answer_spec into what the short-answer prompt
// reads. Absent, empty or unparseable ⇒ nil (the usual prompt); one that does not parse
// is logged, like an invalid llm_prep.
func parseAnswerSpec(log logger.Logger, ans m2m.PendingAnswer) *llm.AnswerSpec {
	if len(ans.AnswerSpec) == 0 || string(ans.AnswerSpec) == "null" {
		return nil
	}
	var wire answerSpecWire
	if err := json.Unmarshal(ans.AnswerSpec, &wire); err != nil {
		log.Warn("answer_spec inválido en pending answer, se ignora",
			"answer_id", ans.AnswerID, "motivo", err.Error())
		return nil
	}
	spec := &llm.AnswerSpec{Rules: wire.Rules}
	for _, a := range wire.Alternatives {
		if t := strings.TrimSpace(a.Text); t != "" {
			spec.Alternatives = append(spec.Alternatives, t)
		}
	}
	if len(spec.Alternatives) == 0 && len(spec.Rules) == 0 {
		return nil
	}
	return spec
}

// parsePrep decodes and validates the llm_prep against the v1 contract. Absent or invalid
// ⇒ nil: the lane falls back to global judgment (D-042.10 §4). An invalid prep is a step
// degradation: it is logged and the answer is reviewed anyway.
func parsePrep(log logger.Logger, ans m2m.PendingAnswer) *questionprep.Prep {
	if len(ans.LLMPrep) == 0 {
		return nil
	}
	prep, err := questionprep.Validate(ans.LLMPrep, ans.QuestionType)
	if err != nil {
		log.Warn("llm_prep inválido en pending answer, se ignora (flujo global)",
			"answer_id", ans.AnswerID, "question_type", ans.QuestionType, "motivo", err.Error())
		return nil
	}
	return prep
}

// enrichExpectedWithPrep adds the prep's normalized items (term/number/date/free) to the
// expected answer as an extra hint for the global prompt.
func enrichExpectedWithPrep(expected string, prep *questionprep.Prep) string {
	if len(prep.Items) == 0 {
		return expected
	}
	norm := strings.Join(prep.Items, ", ")
	if strings.TrimSpace(expected) == "" {
		return norm
	}
	return expected + "\nRespuesta esperada (normalizada): " + norm
}

// nonBlankCriteria returns the non-empty criteria preserving order: with ≥1 the answer is
// graded by criteria; with 0 it falls back to the global rubric, never to a silent 0.
func nonBlankCriteria(criteria []string) []string {
	var out []string
	for _, c := range criteria {
		if strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	}
	return out
}
