package review

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// Qué es una respuesta en blanco (decisión 3 de la HU-INF.5), con sus bordes.
func TestIsBlankAnswer(t *testing.T) {
	cases := []struct {
		student, reference string
		want               bool
	}{
		{"", "París", true},
		{"   ", "París", true},
		{"\t\n", "París", true},
		{".", "París", true},
		{"...", "París", true},
		{"-", "París", true},
		{"?", "París", true},
		{"¿?", "París", true},
		{"no sé", "París", false},
		{"nose", "París", false},
		{"0", "París", false},
		{"½", "0,5", false},
		{"²", "x", false},
		{"Ⅳ", "4", false},
		{"", "½", true},
		{"ñ", "París", false},
		{"   x  ", "París", false},
		// La esperada es un símbolo: la regla no se aplica.
		{"?", "?", false},
		{"", "—", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := isBlankAnswer(c.student, c.reference); got != c.want {
			t.Errorf("isBlankAnswer(%q, %q) = %v, se esperaba %v", c.student, c.reference, got, c.want)
		}
	}
}

func TestReferenceAnswer_RubricWhenNoExpected(t *testing.T) {
	ans := openAnswer("a1")
	ans.ExpectedAnswer = "  "
	ans.Rubric = "Nombra las tres fases."
	if got := referenceAnswer(ans); got != ans.Rubric {
		t.Fatalf("sin esperada, la referencia es la rúbrica; salió %q", got)
	}
}

// El comentario se corta en su tope, contado en caracteres, no en bytes.
func TestCapFeedback(t *testing.T) {
	short := "Bien."
	if capFeedback(short) != short {
		t.Fatal("un comentario corto no se toca")
	}
	long := strings.Repeat("ñ", maxFeedbackRunes+50)
	got := capFeedback(long)
	if utf8.RuneCountInString(got) != maxFeedbackRunes || !utf8.ValidString(got) {
		t.Fatalf("se esperaba un corte en %d caracteres válidos, salieron %d", maxFeedbackRunes, utf8.RuneCountInString(got))
	}
}

func TestVerdictFraction(t *testing.T) {
	for v, want := range map[llm.Verdict]float64{
		llm.VerdictCorrect: 1, llm.VerdictPartial: 0.5, llm.VerdictIncorrect: 0, "": 0,
	} {
		if got := verdictFraction(v); got != want {
			t.Errorf("verdictFraction(%q) = %v, se esperaba %v", v, got, want)
		}
	}
}

func TestScaledPoints(t *testing.T) {
	for _, c := range []struct{ score, points, want float64 }{
		{1, 4, 4}, {0.5, 3, 1.5}, {1.7, 2, 2}, {-1, 2, 0}, {1.0 / 3, 1, 0.33},
	} {
		if got := scaledPoints(c.score, c.points); got != c.want {
			t.Errorf("scaledPoints(%v, %v) = %v, se esperaba %v", c.score, c.points, got, c.want)
		}
	}
}

func TestValidateVerdict(t *testing.T) {
	if validateVerdict(llm.QuestionTypeShortAnswer, llm.VerdictPartial) == nil {
		t.Fatal("la corta es binaria")
	}
	if err := validateVerdict(llm.QuestionTypeOpenEnded, llm.VerdictPartial); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(validateVerdict(llm.QuestionTypeOpenEnded, ""), llm.ErrInvalidOutput) {
		t.Fatal("un veredicto vacío es salida inválida")
	}
}

func TestNonBlankCriteria(t *testing.T) {
	got := nonBlankCriteria([]string{" ", "uno", "", "dos "})
	if len(got) != 2 || got[0] != "uno" || got[1] != "dos " {
		t.Fatalf("%q", got)
	}
	if got := nonBlankCriteria([]string{"", "  ", "\t"}); len(got) != 0 {
		t.Fatalf("todo en blanco: %q", got)
	}
	if got := nonBlankCriteria(nil); len(got) != 0 {
		t.Fatalf("nil: %q", got)
	}
}

func TestParseAnswerSpec(t *testing.T) {
	log := newRecLog()
	a := openAnswer("a1")
	if parseAnswerSpec(log, a) != nil {
		t.Fatal("sin answer_spec, nil")
	}
	a.AnswerSpec = []byte(captureAnswerSpec)
	spec := parseAnswerSpec(log, a)
	if spec == nil || len(spec.Alternatives) != 1 || !spec.Rules["accents"] {
		t.Fatalf("%+v", spec)
	}
	a.AnswerSpec = []byte("{")
	if parseAnswerSpec(log, a) != nil || len(log.byMsg("answer_spec inválido en pending answer, se ignora")) != 1 {
		t.Fatal("uno que no parsea se ignora y se loguea")
	}
}
