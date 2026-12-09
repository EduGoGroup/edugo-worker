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

// Las reglas de la revisión que no dependen del modelo (HU-INF.5): la respuesta en
// blanco, de dónde sale el número en los carriles globales, el tope del comentario y la
// lectura del prep y del answer_spec. Vienen de review_rules.go y de
// attempt_review_processor.go sin cambiar qué se pide.

// blankAnswerFeedback es el comentario fijo de una respuesta en blanco (decisión 4).
const blankAnswerFeedback = "Respuesta en blanco."

// maxFeedbackRunes es el tope del comentario que se propone a la docente (decisión 8).
// Se corta en Go: el esquema del proveedor de pago no admite longitud máxima.
const maxFeedbackRunes = 600

// verdictFraction es la fracción del puntaje que vale un veredicto en los carriles
// globales: correcta, todo; parcial, la mitad; incorrecta, nada (P8).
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

// isBlankAnswer dice si la respuesta del alumno está en blanco: quitados los espacios,
// no tiene ninguna letra ni ningún número («», «   », «.», «...», «-», «?»). «no sé» no
// lo es. Si la referencia tampoco tiene letras ni números (una esperada que es un
// símbolo), la regla no se aplica (decisión 3).
func isBlankAnswer(student, reference string) bool {
	return !hasLetterOrDigit(student) && hasLetterOrDigit(reference)
}

// referenceAnswer es contra qué se mide si una respuesta está en blanco: la esperada o,
// en una larga sin esperada, su rúbrica.
func referenceAnswer(ans m2m.PendingAnswer) string {
	if strings.TrimSpace(ans.ExpectedAnswer) != "" {
		return ans.ExpectedAnswer
	}
	return ans.Rubric
}

// hasLetterOrDigit dice si s tiene alguna letra o algún número. Cuenta cualquier número
// de Unicode (unicode.IsNumber): «½», «²» o «Ⅳ» son una respuesta, no un blanco.
func hasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

// capFeedback corta el comentario en maxFeedbackRunes caracteres.
func capFeedback(s string) string {
	runes := []rune(s)
	if len(runes) <= maxFeedbackRunes {
		return s
	}
	return string(runes[:maxFeedbackRunes])
}

// scaledPoints escala el Score (fracción 0..1) al puntaje de la pregunta y lo redondea a
// 2 decimales. El Score se acota a [0,1] por si el modelo devuelve un valor fuera de rango.
func scaledPoints(score, questionPoints float64) float64 {
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return math.Round(score*questionPoints*100) / 100
}

// validateVerdict comprueba que el veredicto sea uno de los aceptables para el tipo de
// pregunta: short_answer es binario; open_ended (o vacío) admite además el parcial. Los
// pasos del modelo ya revalidan; esto cubre los carriles que derivan el veredicto en Go.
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

// answerSpecWire es la forma de answer_spec que sirve learning (contrato v1, ADR 0049).
type answerSpecWire struct {
	Version      int `json:"version"`
	Alternatives []struct {
		Text string `json:"text"`
	} `json:"alternatives"`
	Rules map[string]bool `json:"rules"`
}

// parseAnswerSpec traduce el answer_spec de una respuesta a lo que lee el prompt de la
// corta. Ausente, vacío o que no parsea ⇒ nil (el prompt de siempre); uno que no parsea
// se loguea, como un llm_prep inválido.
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

// parsePrep decodifica y valida el llm_prep contra el contrato v1. Ausente o inválido ⇒
// nil: el carril cae al juicio global (D-042.10 §4). Un prep inválido es una degradación
// de paso: se loguea y la respuesta se revisa igual.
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

// enrichExpectedWithPrep añade a la respuesta esperada los ítems normalizados del prep
// (term/number/date/free) como pista extra para el prompt global.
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

// nonBlankCriteria devuelve los criterios no vacíos conservando el orden: con ≥1 se
// corrige por criterios; con 0 se cae a la rúbrica global, nunca a un 0 silencioso.
func nonBlankCriteria(criteria []string) []string {
	var out []string
	for _, c := range criteria {
		if strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	}
	return out
}
