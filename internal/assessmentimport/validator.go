package assessmentimport

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Límites anti-abuso por defecto (design 038 §5 / D-038.12). Replican
// DefaultMaxImportQuestions y DefaultMaxImportJSONBytes del validador de learning.
// En el flujo real de import estos límites son configurables por env/escuela
// (deuda 019); aquí son solo los defaults duros para el harness.
const (
	DefaultMaxQuestions   = 100
	DefaultMaxJSONBytes   = 1 << 20 // 1 MiB
	DefaultMaxOptionsPerQ = 10
	maxTitleLen           = 255
)

// Limits agrupa los límites anti-abuso aplicables al validar.
type Limits struct {
	MaxQuestions   int
	MaxJSONBytes   int
	MaxOptionsPerQ int
}

// DefaultLimits devuelve los límites duros por defecto.
func DefaultLimits() Limits {
	return Limits{
		MaxQuestions:   DefaultMaxQuestions,
		MaxJSONBytes:   DefaultMaxJSONBytes,
		MaxOptionsPerQ: DefaultMaxOptionsPerQ,
	}
}

// Issue es un problema de validación puntual. Cuando aplica a una pregunta,
// QuestionIndex es su índice (base 0); vale -1 para problemas del sobre.
type Issue struct {
	QuestionIndex int    `json:"question_index"`
	Field         string `json:"field"`
	Reason        string `json:"reason"`
}

func (i Issue) String() string {
	if i.QuestionIndex < 0 {
		return fmt.Sprintf("[%s] %s", i.Field, i.Reason)
	}
	return fmt.Sprintf("[pregunta %d · %s] %s", i.QuestionIndex, i.Field, i.Reason)
}

// ValidationError agrupa todos los Issue detectados. Su Error() los serializa
// para diagnóstico rápido en el harness.
type ValidationError struct {
	Issues []Issue
}

func (e *ValidationError) Error() string {
	parts := make([]string, len(e.Issues))
	for i, iss := range e.Issues {
		parts[i] = iss.String()
	}
	return fmt.Sprintf("contrato inválido (%d problemas): %s", len(e.Issues), strings.Join(parts, "; "))
}

// Validate parsea y valida raw contra las reglas del contrato v1 (design 038 §5).
// Devuelve el Contract parseado y, si hay problemas, un *ValidationError con el
// detalle por pregunta. El primer valor de retorno es útil incluso ante error
// parcial (p.ej. para inspección en el harness) salvo que el JSON no parsee.
func Validate(raw []byte, limits Limits) (*Contract, error) {
	if limits.MaxQuestions == 0 {
		limits = DefaultLimits()
	}

	if len(raw) > limits.MaxJSONBytes {
		return nil, &ValidationError{Issues: []Issue{{
			QuestionIndex: -1,
			Field:         "<json>",
			Reason:        fmt.Sprintf("el JSON pesa %d bytes; máximo %d", len(raw), limits.MaxJSONBytes),
		}}}
	}

	var c Contract
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		// Reintentar tolerando campos extra: un LLM puede añadir claves de más y
		// aun así producir un draft utilizable. El harness reporta ambos casos.
		if err2 := json.Unmarshal(raw, &c); err2 != nil {
			return nil, &ValidationError{Issues: []Issue{{
				QuestionIndex: -1,
				Field:         "<json>",
				Reason:        "no es JSON válido del contrato: " + err2.Error(),
			}}}
		}
	}

	var issues []Issue

	if c.Format != FormatID {
		issues = append(issues, Issue{-1, "format", fmt.Sprintf("se esperaba %q (re-exporta la plantilla); llegó %q", FormatID, c.Format)})
	}
	if c.Version != SupportedVersion {
		issues = append(issues, Issue{-1, "version", fmt.Sprintf("versión %d no soportada; re-exporta la plantilla (soportada: %d)", c.Version, SupportedVersion)})
	}

	title := strings.TrimSpace(c.Assessment.Title)
	if title == "" {
		issues = append(issues, Issue{-1, "assessment.title", "el título no puede estar vacío"})
	} else if len(title) > maxTitleLen {
		issues = append(issues, Issue{-1, "assessment.title", fmt.Sprintf("el título excede %d caracteres", maxTitleLen)})
	}
	if ps := c.Assessment.PassingScore; ps != nil && (*ps < 1 || *ps > 100) {
		issues = append(issues, Issue{-1, "assessment.passing_score", "debe estar entre 1 y 100"})
	}

	if len(c.Questions) == 0 {
		issues = append(issues, Issue{-1, "questions", "el contrato no trae preguntas"})
	}
	if len(c.Questions) > limits.MaxQuestions {
		issues = append(issues, Issue{-1, "questions", fmt.Sprintf("%d preguntas exceden el máximo de %d", len(c.Questions), limits.MaxQuestions)})
	}

	for i, q := range c.Questions {
		issues = append(issues, validateQuestion(i, q, limits)...)
	}

	if len(issues) > 0 {
		return &c, &ValidationError{Issues: issues}
	}
	return &c, nil
}

func validateQuestion(idx int, q Question, limits Limits) []Issue {
	var issues []Issue

	if strings.TrimSpace(q.QuestionText) == "" {
		issues = append(issues, Issue{idx, "question_text", "no puede estar vacío"})
	}

	if _, ok := validQuestionTypes[q.QuestionType]; !ok {
		issues = append(issues, Issue{idx, "question_type", fmt.Sprintf("tipo desconocido %q", q.QuestionType)})
		// Sin tipo válido no tiene sentido validar opciones/correct_answer.
		return issues
	}

	if len(q.Options) > limits.MaxOptionsPerQ {
		issues = append(issues, Issue{idx, "options", fmt.Sprintf("%d opciones exceden el máximo de %d", len(q.Options), limits.MaxOptionsPerQ)})
	}

	options := make([]string, len(q.Options))
	for i, opt := range q.Options {
		options[i] = opt.OptionText
	}
	for _, broken := range append(CheckOptions(q.QuestionType, options), CheckCorrectAnswer(q.QuestionType, options, q.CorrectAnswer)...) {
		if strings.HasPrefix(broken.Field, "options[") {
			broken.Field += ".option_text"
		}
		issues = append(issues, Issue{idx, broken.Field, broken.Reason})
	}

	// difficulty: null o easy/medium/hard.
	if q.Difficulty != nil {
		d := strings.ToLower(strings.TrimSpace(*q.Difficulty))
		if d != "" {
			if _, ok := validDifficulties[d]; !ok {
				issues = append(issues, Issue{idx, "difficulty", fmt.Sprintf("valor %q no normalizable a easy/medium/hard", *q.Difficulty)})
			}
		}
	}

	if q.Points != nil && *q.Points < 0 {
		issues = append(issues, Issue{idx, "points", "no puede ser negativo"})
	}

	return issues
}

// Las reglas de las opciones y de la correcta son las del editor de learning
// (domain/question_rules.go, AR-06.7c): lo que se genera se tiene que poder editar. Las usan
// el contrato del banco y el validador de candidatas, que es el que decide en producción.

// minOptions es cuántas opciones pide cada tipo que las lleva.
var minOptions = map[string]int{QuestionTypeMultipleChoice: 2, QuestionTypeMultipleSelect: 3}

// RuleIssue es una regla rota de una pregunta: options, options[i] o correct_answer.
type RuleIssue struct{ Field, Reason string }

// sameOption: no cuentan ni las mayúsculas ni los espacios de los lados.
func sameOption(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// CheckOptions mira cuántas opciones hay y que ninguna esté en blanco ni repetida.
func CheckOptions(questionType string, options []string) []RuleIssue {
	var issues []RuleIssue
	minimum, takesOptions := minOptions[questionType]
	switch {
	case !takesOptions && len(options) > 0:
		issues = append(issues, RuleIssue{"options", questionType + " no debe llevar opciones"})
	case len(options) < minimum:
		issues = append(issues, RuleIssue{"options", fmt.Sprintf("%s requiere al menos %d opciones", questionType, minimum)})
	}
	for i, option := range options {
		field := fmt.Sprintf("options[%d]", i)
		repeated := func(other string) bool { return sameOption(other, option) }
		switch {
		case strings.TrimSpace(option) == "":
			issues = append(issues, RuleIssue{field, "no puede estar vacío"})
		case slices.ContainsFunc(options[:i], repeated):
			issues = append(issues, RuleIssue{field, fmt.Sprintf("%q está repetida", option)})
		}
	}
	return issues
}

// CheckCorrectAnswer mira la correcta según el tipo: una lista en multiple_select, un texto en
// los demás y nada en open_ended. Aquí la correcta copia la opción letra por letra, que es lo
// que pide el prompt: learning perdona mayúsculas y espacios, y esto nunca deja pasar de más.
func CheckCorrectAnswer(questionType string, options []string, raw json.RawMessage) []RuleIssue {
	broken := func(reason string) []RuleIssue { return []RuleIssue{{"correct_answer", reason}} }
	if questionType == QuestionTypeOpenEnded {
		return nil
	}
	if len(raw) == 0 {
		return broken("obligatorio para este tipo de pregunta")
	}
	if questionType == QuestionTypeMultipleSelect {
		return checkCorrectList(options, raw)
	}

	var answer string
	if err := json.Unmarshal(raw, &answer); err != nil {
		return broken(questionType + " espera un string")
	}
	switch questionType {
	case QuestionTypeTrueFalse:
		if !sameOption(answer, "true") && !sameOption(answer, "false") {
			return broken("true_false espera 'true' o 'false'")
		}
	case QuestionTypeMultipleChoice:
		if !slices.Contains(options, answer) {
			return broken(fmt.Sprintf("%q no coincide (match exacto) con ninguna opción", answer))
		}
	default: // short_answer: un texto libre
		if strings.TrimSpace(answer) == "" {
			return broken("no puede estar vacío")
		}
	}
	return nil
}

func checkCorrectList(options []string, raw json.RawMessage) []RuleIssue {
	var answers []string
	if err := json.Unmarshal(raw, &answers); err != nil {
		return []RuleIssue{{"correct_answer", "multiple_select espera un array JSON de textos"}}
	}
	// La misma correcta escrita dos veces es una.
	if !slices.ContainsFunc(answers, func(answer string) bool { return !sameOption(answer, answers[0]) }) {
		return []RuleIssue{{"correct_answer", "multiple_select requiere al menos 2 respuestas correctas distintas"}}
	}
	var issues []RuleIssue
	for _, answer := range answers {
		if !slices.Contains(options, answer) {
			issues = append(issues, RuleIssue{"correct_answer", fmt.Sprintf("%q no coincide con ninguna opción", answer)})
		}
	}
	return issues
}
