package assessmentimport

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

const validJSON = `{
  "format": "edugo.assessment_import",
  "version": 1,
  "assessment": {"title": "Fotosíntesis", "passing_score": 60},
  "questions": [
    {
      "question_text": "¿Pigmento principal?",
      "question_type": "multiple_choice",
      "options": [
        {"option_text": "Clorofila", "sort_order": 1},
        {"option_text": "Melanina", "sort_order": 2}
      ],
      "correct_answer": "Clorofila",
      "points": 1,
      "difficulty": "easy"
    },
    {
      "question_text": "El agua se divide en la fase luminosa",
      "question_type": "true_false",
      "options": [],
      "correct_answer": "true"
    },
    {
      "question_text": "Selecciona los productos",
      "question_type": "multiple_select",
      "options": [
        {"option_text": "Glucosa"},
        {"option_text": "Oxígeno"},
        {"option_text": "Hierro"}
      ],
      "correct_answer": ["Glucosa", "Oxígeno"]
    },
    {
      "question_text": "Explica por qué las hojas son verdes",
      "question_type": "open_ended"
    }
  ]
}`

func TestValidate_OK(t *testing.T) {
	c, err := Validate([]byte(validJSON), DefaultLimits())
	if err != nil {
		t.Fatalf("esperaba válido, obtuve: %v", err)
	}
	if c.Assessment.Title != "Fotosíntesis" {
		t.Fatalf("título inesperado: %q", c.Assessment.Title)
	}
	if len(c.Questions) != 4 {
		t.Fatalf("esperaba 4 preguntas, hay %d", len(c.Questions))
	}
}

func TestValidate_BadFormatAndVersion(t *testing.T) {
	j := `{"format":"otro","version":2,"assessment":{"title":"x"},"questions":[{"question_text":"q","question_type":"open_ended"}]}`
	_, err := Validate([]byte(j), DefaultLimits())
	if err == nil {
		t.Fatal("esperaba error por format/version")
	}
	ve := err.(*ValidationError)
	if !hasField(ve, "format") || !hasField(ve, "version") {
		t.Fatalf("esperaba issues de format y version, obtuve: %v", ve.Issues)
	}
}

func TestValidate_UnknownQuestionType(t *testing.T) {
	j := `{"format":"edugo.assessment_import","version":1,"assessment":{"title":"x"},"questions":[{"question_text":"q","question_type":"essay"}]}`
	_, err := Validate([]byte(j), DefaultLimits())
	if err == nil {
		t.Fatal("esperaba error por tipo desconocido")
	}
	if !hasField(err.(*ValidationError), "question_type") {
		t.Fatalf("esperaba issue de question_type: %v", err)
	}
}

func TestValidate_MultipleChoiceCorrectAnswerMustMatchOption(t *testing.T) {
	j := `{"format":"edugo.assessment_import","version":1,"assessment":{"title":"x"},
	"questions":[{"question_text":"q","question_type":"multiple_choice",
	"options":[{"option_text":"A"},{"option_text":"B"}],"correct_answer":"Z"}]}`
	_, err := Validate([]byte(j), DefaultLimits())
	if err == nil {
		t.Fatal("esperaba error: correct_answer no coincide")
	}
	if !hasField(err.(*ValidationError), "correct_answer") {
		t.Fatalf("esperaba issue de correct_answer: %v", err)
	}
}

func TestValidate_MultipleChoiceTooFewOptions(t *testing.T) {
	j := `{"format":"edugo.assessment_import","version":1,"assessment":{"title":"x"},
	"questions":[{"question_text":"q","question_type":"multiple_choice",
	"options":[{"option_text":"A"}],"correct_answer":"A"}]}`
	_, err := Validate([]byte(j), DefaultLimits())
	if err == nil {
		t.Fatal("esperaba error por menos de 2 opciones")
	}
}

func TestValidate_TrueFalseWithOptionsRejected(t *testing.T) {
	j := `{"format":"edugo.assessment_import","version":1,"assessment":{"title":"x"},
	"questions":[{"question_text":"q","question_type":"true_false",
	"options":[{"option_text":"A"}],"correct_answer":"true"}]}`
	_, err := Validate([]byte(j), DefaultLimits())
	if err == nil {
		t.Fatal("esperaba error: true_false no debe llevar opciones")
	}
}

func TestValidate_OpenEndedNeedsNoCorrectAnswer(t *testing.T) {
	j := `{"format":"edugo.assessment_import","version":1,"assessment":{"title":"x"},
	"questions":[{"question_text":"q","question_type":"open_ended"}]}`
	if _, err := Validate([]byte(j), DefaultLimits()); err != nil {
		t.Fatalf("open_ended sin correct_answer debe ser válido: %v", err)
	}
}

func TestValidate_EmptyTitle(t *testing.T) {
	j := `{"format":"edugo.assessment_import","version":1,"assessment":{"title":"   "},
	"questions":[{"question_text":"q","question_type":"open_ended"}]}`
	_, err := Validate([]byte(j), DefaultLimits())
	if err == nil || !hasField(err.(*ValidationError), "assessment.title") {
		t.Fatalf("esperaba issue de título vacío: %v", err)
	}
}

func TestValidate_PassingScoreOutOfRange(t *testing.T) {
	j := `{"format":"edugo.assessment_import","version":1,"assessment":{"title":"x","passing_score":150},
	"questions":[{"question_text":"q","question_type":"open_ended"}]}`
	_, err := Validate([]byte(j), DefaultLimits())
	if err == nil || !hasField(err.(*ValidationError), "assessment.passing_score") {
		t.Fatalf("esperaba issue de passing_score: %v", err)
	}
}

func TestValidate_TooManyQuestions(t *testing.T) {
	limits := Limits{MaxQuestions: 1, MaxJSONBytes: DefaultMaxJSONBytes, MaxOptionsPerQ: DefaultMaxOptionsPerQ}
	_, err := Validate([]byte(validJSON), limits)
	if err == nil {
		t.Fatal("esperaba error por exceso de preguntas")
	}
}

func TestValidate_JSONTooBig(t *testing.T) {
	limits := Limits{MaxQuestions: DefaultMaxQuestions, MaxJSONBytes: 10, MaxOptionsPerQ: DefaultMaxOptionsPerQ}
	_, err := Validate([]byte(validJSON), limits)
	if err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("esperaba error por tamaño: %v", err)
	}
}

func TestValidate_NotJSON(t *testing.T) {
	_, err := Validate([]byte("esto no es json"), DefaultLimits())
	if err == nil {
		t.Fatal("esperaba error por JSON inválido")
	}
}

func hasField(ve *ValidationError, field string) bool {
	for _, iss := range ve.Issues {
		if iss.Field == field {
			return true
		}
	}
	return false
}

// La misma regla que el editor de learning (AR-06.7c), en el contrato del banco de medida.
func TestValidate_ChoiceRules(t *testing.T) {
	question := func(kind, options, correct string) string {
		return fmt.Sprintf(`{"format":"edugo.assessment_import","version":1,"assessment":{"title":"x"},
		"questions":[{"question_text":"q","question_type":%q,"options":%s,"correct_answer":%s}]}`, kind, options, correct)
	}
	const two, three = `[{"option_text":"A"},{"option_text":"B"}]`, `[{"option_text":"A"},{"option_text":"B"},{"option_text":"C"}]`
	for name, tc := range map[string]struct{ raw, field string }{
		"varias, con dos opciones":            {question("multiple_select", two, `["A","B"]`), "options"},
		"varias, con una correcta":            {question("multiple_select", three, `["A"]`), "correct_answer"},
		"varias, la misma correcta dos veces": {question("multiple_select", three, `["A","A"]`), "correct_answer"},
		"una opción repetida":                 {question("multiple_choice", `[{"option_text":"A"},{"option_text":" a"}]`, `"A"`), "options[1].option_text"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Validate([]byte(tc.raw), DefaultLimits())
			var ve *ValidationError
			if !errors.As(err, &ve) || !hasField(ve, tc.field) {
				t.Fatalf("se esperaba un fallo en %s: %v", tc.field, err)
			}
		})
	}
}

// Con 0 aprobaría todo el mundo: la nota de corte va de 1 a 100, como en learning.
func TestValidate_PassingScoreFromOne(t *testing.T) {
	for score, valid := range map[int]bool{0: false, 1: true, 100: true, 101: false} {
		raw := strings.Replace(validJSON, `"passing_score": 60`, fmt.Sprintf(`"passing_score": %d`, score), 1)
		if _, err := Validate([]byte(raw), DefaultLimits()); (err == nil) != valid {
			t.Errorf("passing_score %d: err = %v, se esperaba válido = %v", score, err, valid)
		}
	}
}
