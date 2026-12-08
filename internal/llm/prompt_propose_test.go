package llm

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// proposeFixture es la entrada fija de los tests de «preguntar» por tipo: el largo del
// prompt se mide con ella.
func proposeFixture(questionType string) ProposeQuestionsInput {
	return ProposeQuestionsInput{
		Artifacts: materialpipeline.ChunkArtifactsV1{
			Version:        1,
			MainIdeas:      []string{"La clorofila absorbe la luz"},
			SecondaryIdeas: []string{"Las hojas se ven verdes"},
			ChunkTopic:     "La clorofila",
		},
		QuestionType: questionType,
		Language:     "es",
	}
}

func TestProposeQuestionTypes_FixedOrder(t *testing.T) {
	want := []string{"multiple_choice", "multiple_select", "true_false", "short_answer", "open_ended"}
	got := ProposeQuestionTypes()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("types %v, want %v", got, want)
	}
	// The caller cannot change the order for the next one.
	got[0] = "x"
	if ProposeQuestionTypes()[0] != "multiple_choice" {
		t.Fatal("ProposeQuestionTypes returned its own slice")
	}
}

func TestProposeCallKind_OnePerType(t *testing.T) {
	want := map[string]CallKind{
		"multiple_choice": CallProposeMultipleChoice,
		"multiple_select": CallProposeMultipleSelect,
		"true_false":      CallProposeTrueFalse,
		"short_answer":    CallProposeShortAnswer,
		"open_ended":      CallProposeOpenEnded,
	}
	for qt, kind := range want {
		got, ok := ProposeCallKind(qt)
		if !ok || got != kind {
			t.Errorf("ProposeCallKind(%q) = %q, %v; want %q", qt, got, ok, kind)
		}
	}
	if _, ok := ProposeCallKind("essay"); ok {
		t.Error("an unknown type has a call kind")
	}
	if p := BuildProposeQuestionsPrompt(proposeFixture("essay")); p != "" {
		t.Error("an unknown type builds a prompt")
	}
}

// Each prompt names only its own type: the other four never appear (D1).
func TestBuildProposeQuestionsPrompt_OnlyItsType(t *testing.T) {
	for _, qt := range ProposeQuestionTypes() {
		p := BuildProposeQuestionsPrompt(proposeFixture(qt))
		if !strings.Contains(p, `"question_type" es SIEMPRE "`+qt+`"`) {
			t.Errorf("%s: the prompt does not pin its type", qt)
		}
		for _, other := range ProposeQuestionTypes() {
			if other != qt && strings.Contains(p, other) {
				t.Errorf("%s: the prompt names another type, %s", qt, other)
			}
		}
	}
}

func TestBuildProposeQuestionsPrompt_TopicIdeasAndCommonRules(t *testing.T) {
	for _, qt := range ProposeQuestionTypes() {
		p := BuildProposeQuestionsPrompt(proposeFixture(qt))
		for _, want := range []string{
			"TEMA DEL TROZO:\nLa clorofila",
			"IDEAS PRINCIPALES:\n- La clorofila absorbe la luz",
			"IDEAS SECUNDARIAS:\n- Las hojas se ven verdes",
			`{"candidates":[]}`, // la lista vacía es válida
			"\"version\" es SIEMPRE 1",
			"source_ideas",
			"AUTOCONTENIDO",
			"SOLO a partir de las ideas",
			"SEGURIDAD",
			"Ejemplo de forma (no copies su contenido)",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("%s: the prompt is missing %q", qt, want)
			}
		}
		// Reglas delante, ideas detrás (D9).
		if strings.Index(p, "AUTOCONTENIDO") > strings.Index(p, "IDEAS PRINCIPALES") {
			t.Errorf("%s: the ideas come before the rules", qt)
		}
	}
}

func TestBuildProposeQuestionsPrompt_WithoutSecondaryIdeas(t *testing.T) {
	in := proposeFixture("true_false")
	in.Artifacts.SecondaryIdeas = nil
	if p := BuildProposeQuestionsPrompt(in); strings.Contains(p, "IDEAS SECUNDARIAS") {
		t.Error("without secondary ideas the prompt paints their block")
	}
}

func TestBuildProposeQuestionsPrompt_TypeRules(t *testing.T) {
	cases := map[string][]string{
		"multiple_choice": {"MÁXIMO 2 preguntas", "ARREGLO de 4 textos", "UNA sola es correcta", "COPIA EXACTAMENTE", "NUNCA letras (A, B, C)"},
		"multiple_select": {"MÁXIMO 2 preguntas", "SOLO si una idea enumera 2 o más elementos", "ARREGLO de 2 o más strings", "COPIAN EXACTAMENTE"},
		"true_false":      {"MÁXIMO 2 preguntas", "UNA afirmación", `"true"`, `"false"`, "OMITE \"options\""},
		"short_answer":    {"MÁXIMO 2 preguntas", "pocas palabras", "UN string breve", "OMITE \"options\""},
		"open_ended":      {"MÁXIMO 1 pregunta.", "\"explanation\" es OBLIGATORIA", "«Debe mencionar:»", "OMITE \"options\" y \"correct_answer\""},
	}
	for qt, wants := range cases {
		p := BuildProposeQuestionsPrompt(proposeFixture(qt))
		for _, want := range wants {
			if !strings.Contains(p, want) {
				t.Errorf("%s: the rules are missing %q", qt, want)
			}
		}
		if ProposeMaxQuestions(qt) != map[bool]int{true: 1, false: 2}[qt == "open_ended"] {
			t.Errorf("%s: max %d", qt, ProposeMaxQuestions(qt))
		}
	}
}

// Un ejemplo roto enseñaría al modelo a romper el contrato: el ejemplo de cada tipo pasa
// el mismo validador que las candidatas del modelo, es de su tipo y va en su prompt.
func TestProposeExamples_PassContractAndMatchType(t *testing.T) {
	for _, qt := range ProposeQuestionTypes() {
		spec := proposeSpecs[qt]
		c, verr := materialpipeline.ValidateCandidatePayload([]byte(spec.example))
		if verr != nil {
			t.Errorf("%s: the example breaks the contract: %v", qt, verr)
			continue
		}
		if c.QuestionType != qt || len(c.SourceIdeas) == 0 {
			t.Errorf("%s: the example is %q with %d source ideas", qt, c.QuestionType, len(c.SourceIdeas))
		}
		if !strings.Contains(BuildProposeQuestionsPrompt(proposeFixture(qt)), spec.example) {
			t.Errorf("%s: its prompt does not show its example", qt)
		}
		if n := strings.Count(BuildProposeQuestionsPrompt(proposeFixture(qt)), `"version":1`); n != 2 {
			t.Errorf("%s: the prompt shows \"version\":1 %d times, want 2 (the shape and the example)", qt, n)
		}
	}
	open, _ := materialpipeline.ValidateCandidatePayload([]byte(proposeExampleOpenEnded))
	if open == nil || !strings.HasPrefix(open.Explanation, "Debe mencionar:") || len(open.CorrectAnswer) != 0 {
		t.Error("the open-ended example does not teach a rubric without correct_answer")
	}
}

// proposeTypePromptMaxRunes es el tope de largo de cada prompt de «preguntar» con
// proposeFixture (ADR 0048, punto 3). La llamada única medía 4.532 runas; cada prompt de
// un tipo, sin las reglas de los otros cuatro, tiene que quedar por debajo. El tope deja
// un margen corto para que alargarlo sea una decisión y no un descuido.
const proposeTypePromptMaxRunes = 3200

func TestBuildProposeQuestionsPrompt_LengthCap(t *testing.T) {
	for _, qt := range ProposeQuestionTypes() {
		p := BuildProposeQuestionsPrompt(proposeFixture(qt))
		n := utf8.RuneCountInString(p)
		if n > proposeTypePromptMaxRunes {
			t.Errorf("%s: the prompt is %d runes long, cap is %d", qt, n, proposeTypePromptMaxRunes)
		}
		t.Logf("%s prompt length: %d runes (cap %d)", qt, n, proposeTypePromptMaxRunes)
	}
}
