package llm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

func verifyFixture(c materialpipeline.CandidatePayloadV1) VerifyCandidateRequest {
	return VerifyCandidateRequest{
		Ideas:     []string{"La clorofila absorbe la luz", "Las hojas se ven verdes"},
		Candidate: c,
		Language:  "es",
	}
}

// The prompt carries the ideas and ONE candidate: its statement, options and marked answer.
func TestBuildVerifyCandidatePrompt_OneCandidate(t *testing.T) {
	c := materialpipeline.CandidatePayloadV1{
		Version: 1, QuestionType: "multiple_choice", QuestionText: "¿Qué absorbe la clorofila?",
		Options: []string{"La luz", "El suelo", "La sal", "El viento"}, CorrectAnswer: json.RawMessage(`"La luz"`),
		Explanation: "NO DEBE SALIR", SourceIdeas: []string{"NI ESTO"},
	}
	p := BuildVerifyCandidatePrompt(verifyFixture(c))
	for _, want := range []string{
		"IDEAS DEL MATERIAL:\n- La clorofila absorbe la luz\n- Las hojas se ven verdes",
		"PREGUNTA (multiple_choice):\n<<<\n¿Qué absorbe la clorofila?\n>>>",
		"OPCIONES:\n- La luz\n- El suelo\n- La sal\n- El viento",
		"RESPUESTA MARCADA COMO CORRECTA:\nLa luz",
		`{"verdict":"supported|unsupported"}`,
		"alguna opción NO marcada también es correcta",
		"SEGURIDAD",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("the prompt is missing %q", want)
		}
	}
	// It judges the answer, not the model's own justification or sources.
	for _, not := range []string{"NO DEBE SALIR", "NI ESTO", "RÚBRICA"} {
		if strings.Contains(p, not) {
			t.Errorf("the prompt carries %q", not)
		}
	}
	if strings.Count(p, "PREGUNTA (") != 1 {
		t.Error("the prompt carries more than one candidate")
	}
}

func TestBuildVerifyCandidatePrompt_AnswerShapes(t *testing.T) {
	ms := materialpipeline.CandidatePayloadV1{QuestionType: "multiple_select", QuestionText: "q", Options: []string{"A", "B", "C"}, CorrectAnswer: json.RawMessage(`["A","C"]`)}
	if p := BuildVerifyCandidatePrompt(verifyFixture(ms)); !strings.Contains(p, "RESPUESTA MARCADA COMO CORRECTA:\n- A\n- C\n") {
		t.Error("multiple_select: the marked answers are not one per line")
	}
	tf := materialpipeline.CandidatePayloadV1{QuestionType: "true_false", QuestionText: "La luz es verde.", CorrectAnswer: json.RawMessage(`"false"`)}
	p := BuildVerifyCandidatePrompt(verifyFixture(tf))
	if !strings.Contains(p, "RESPUESTA MARCADA COMO CORRECTA:\nfalso\n") || strings.Contains(p, "OPCIONES:") {
		t.Error("true_false: the answer is not said in words, or it shows options")
	}
}

// The open-ended carries its rubric, judged instead of an answer.
func TestBuildVerifyCandidatePrompt_OpenEndedRubric(t *testing.T) {
	oe := materialpipeline.CandidatePayloadV1{QuestionType: "open_ended", QuestionText: "Explica por qué.", Explanation: "Debe mencionar: la clorofila"}
	p := BuildVerifyCandidatePrompt(verifyFixture(oe))
	if !strings.Contains(p, "RÚBRICA:\nDebe mencionar: la clorofila") || !strings.Contains(p, "juzga la RÚBRICA") {
		t.Error("the open-ended prompt does not carry its rubric")
	}
	if strings.Contains(p, "RESPUESTA MARCADA COMO CORRECTA:") {
		t.Error("the open-ended prompt asks for a marked answer")
	}
}

// The schema admits only the verdict, with two values.
func TestVerifySchema_OnlyTheVerdict(t *testing.T) {
	var doc struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(VerifySchema.JSON(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Properties) != 1 || strings.Join(doc.Required, ",") != "verdict" ||
		strings.Join(doc.Properties["verdict"].Enum, ",") != "supported,unsupported" {
		t.Fatalf("schema %s", VerifySchema.JSON())
	}
}

func TestDecodeVerifyOutput(t *testing.T) {
	for out, want := range map[string]VerifyVerdict{
		`{"verdict":"supported"}`:                   VerifySupported,
		`{"verdict":"Unsupported"}`:                 VerifyUnsupported,
		"```json\n{\"verdict\":\"supported\"}\n```": VerifySupported,
	} {
		got, err := DecodeVerifyOutput(out)
		if err != nil || got != want {
			t.Errorf("%q: %q, %v", out, got, err)
		}
	}
	for _, bad := range []string{`{"verdict":"maybe"}`, `{"score":1}`, "no json"} {
		if _, err := DecodeVerifyOutput(bad); !errors.Is(err, ErrLLMQuality) {
			t.Errorf("%q: want a quality error, got %v", bad, err)
		}
	}
}
