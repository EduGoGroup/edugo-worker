package llm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestVerdictSchema_Validate(t *testing.T) {
	schema := VerdictSchema(BinaryVerdicts)
	cases := []struct {
		name string
		raw  string
		ok   bool
	}{
		{"válida", `{"verdict":"correct","score":1,"feedback":"bien"}`, true},
		{"veredicto en mayúsculas", `{"verdict":"INCORRECT","score":0,"feedback":"no"}`, true},
		{"score fuera de rango: no se rechaza", `{"verdict":"correct","score":5000000000000000,"feedback":"x"}`, true},
		{"clave de más: no se rechaza", `{"verdict":"correct","score":1,"feedback":"x","extra":1}`, true},
		{"falta score", `{"verdict":"correct","feedback":"x"}`, false},
		{"falta veredicto", `{"score":1,"feedback":"x"}`, false},
		{"objeto vacío", `{}`, false},
		{"veredicto fuera de la lista", `{"verdict":"partial","score":0.5,"feedback":"x"}`, false},
		{"veredicto inventado", `{"verdict":"maybe","score":0.5,"feedback":"x"}`, false},
		{"score como cadena", `{"verdict":"correct","score":"1.0","feedback":"x"}`, false},
		{"feedback como número", `{"verdict":"correct","score":1,"feedback":3}`, false},
		{"no es objeto", `["correct"]`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := schema.Validate(json.RawMessage(c.raw))
			if c.ok && err != nil {
				t.Fatalf("se esperaba válida, salió %v", err)
			}
			if !c.ok && !errors.Is(err, ErrInvalidOutput) {
				t.Fatalf("se esperaba ErrInvalidOutput, salió %v", err)
			}
		})
	}
}

func TestReviewVerdicts_ByQuestionType(t *testing.T) {
	if got := ReviewVerdicts(QuestionTypeShortAnswer); len(got) != 2 {
		t.Fatalf("la corta es binaria, salió %v", got)
	}
	for _, qt := range []string{QuestionTypeOpenEnded, ""} {
		if got := ReviewVerdicts(qt); len(got) != 3 || got[1] != VerdictPartial {
			t.Fatalf("%q admite el parcial, salió %v", qt, got)
		}
	}
}

func TestOutputSchema_JSON(t *testing.T) {
	got := string(VerdictSchema(BinaryVerdicts).JSON())
	for _, want := range []string{`"type":"object"`, `"enum":["correct","incorrect"]`, `"required":["verdict","score","feedback"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("el esquema no lleva %s: %s", want, got)
		}
	}
	if err := IdeasSchema.Validate(json.RawMessage(`{"ideas":["a",2]}`)); !errors.Is(err, ErrInvalidOutput) {
		t.Fatalf("una idea que no es cadena: se esperaba ErrInvalidOutput, salió %v", err)
	}
}

func TestValidateVerdictOutput(t *testing.T) {
	res, err := ValidateVerdictOutput(ReviewResult{Verdict: " Correct "}, BinaryVerdicts)
	if err != nil || res.Verdict != VerdictCorrect {
		t.Fatalf("sin crudo se valida el veredicto y se normaliza: %v %q", err, res.Verdict)
	}
	withRaw := ReviewResult{Verdict: VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct"}`)}
	if _, err := ValidateVerdictOutput(withRaw, BinaryVerdicts); !errors.Is(err, ErrInvalidOutput) {
		t.Fatalf("con crudo manda el esquema entero (falta score): %v", err)
	}
}

func TestValidateVerdictOutput_Cases(t *testing.T) {
	t.Run("válida: veredicto en minúsculas", func(t *testing.T) {
		res, err := ValidateVerdictOutput(ReviewResult{Verdict: "Correct", Score: 1}, BinaryVerdicts)
		if err != nil || res.Verdict != VerdictCorrect {
			t.Fatalf("se esperaba correct: %v %q", err, res.Verdict)
		}
	})
	t.Run("veredicto fuera de la lista: salida inválida, nunca un «no»", func(t *testing.T) {
		_, err := ValidateVerdictOutput(ReviewResult{Verdict: "maybe"}, BinaryVerdicts)
		if !errors.Is(err, ErrInvalidOutput) || !errors.Is(err, ErrLLMQuality) {
			t.Fatalf("se esperaba ErrInvalidOutput (calidad): %v", err)
		}
	})
	t.Run("el crudo se revalida contra el esquema", func(t *testing.T) {
		_, err := ValidateVerdictOutput(ReviewResult{Verdict: VerdictCorrect, Raw: json.RawMessage(`{}`)}, BinaryVerdicts)
		if !errors.Is(err, ErrInvalidOutput) {
			t.Fatalf("un {} no pasa el esquema: %v", err)
		}
	})
}

func TestDecodeVerdictOutput(t *testing.T) {
	res, err := DecodeVerdictOutput("```json\n{\"verdict\":\"Partial\",\"score\":0.5,\"feedback\":\"x\"}\n```", "corrección")
	if err != nil || res.Verdict != "Partial" || len(res.Raw) == 0 {
		t.Fatalf("decodifica sin validar y adjunta el crudo: %v %q %s", err, res.Verdict, res.Raw)
	}
	for _, out := range []string{"", "sin json", `{"verdict":"correct","score":"1"}`} {
		_, err := DecodeVerdictOutput(out, "corrección")
		if !errors.Is(err, ErrLLMQuality) || !strings.Contains(err.Error(), "no parseable") {
			t.Fatalf("%q: se esperaba un error de calidad «no parseable», salió %v", out, err)
		}
	}
}

func TestCriterionVerdictSchema_JSON_VerdictOnly(t *testing.T) {
	const want = `{"type":"object","properties":{"verdict":{"type":"string","enum":["correct","incorrect"]}},"required":["verdict"]}`
	if got := string(CriterionVerdictSchema.JSON()); got != want {
		t.Fatalf("CriterionVerdictSchema.JSON() distinto:\n got: %s\nwant: %s", got, want)
	}
}

func TestSchemas_JSON_BytesUnchanged(t *testing.T) {
	cases := []struct {
		name string
		got  json.RawMessage
		want string
	}{
		{
			name: "VerdictSchema binario",
			got:  VerdictSchema(BinaryVerdicts).JSON(),
			want: `{"type":"object","properties":{"feedback":{"type":"string"},"score":{"type":"number"},"verdict":{"type":"string","enum":["correct","incorrect"]}},"required":["verdict","score","feedback"]}`,
		},
		{
			name: "VerdictSchema tres veredictos",
			got:  VerdictSchema(ReviewVerdicts(QuestionTypeOpenEnded)).JSON(),
			want: `{"type":"object","properties":{"feedback":{"type":"string"},"score":{"type":"number"},"verdict":{"type":"string","enum":["correct","partial","incorrect"]}},"required":["verdict","score","feedback"]}`,
		},
		{
			name: "IdeasSchema",
			got:  IdeasSchema.JSON(),
			want: `{"type":"object","properties":{"ideas":{"type":"array","items":{"type":"string"}}},"required":["ideas"]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if string(tc.got) != tc.want {
				t.Fatalf("bytes distintos:\n got: %s\nwant: %s", tc.got, tc.want)
			}
		})
	}
}

func TestCriterionVerdictSchema_Validate(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		ok   bool
	}{
		{"solo verdict correct", `{"verdict":"correct"}`, true},
		{"solo verdict incorrect", `{"verdict":"incorrect"}`, true},
		{"tres claves válidas", `{"verdict":"correct","score":1,"feedback":"bien"}`, true},
		{"tres claves con score cadena: se acepta (solo se valida verdict)", `{"verdict":"correct","score":"uno","feedback":"bien"}`, true},
		{"tres claves con feedback número: se acepta (solo se valida verdict)", `{"verdict":"correct","score":1,"feedback":42}`, true},
		{"veredicto en mayúsculas", `{"verdict":"INCORRECT"}`, true},
		{"clave de más: no se rechaza", `{"verdict":"correct","extra":1}`, true},
		{"falta veredicto", `{"score":1,"feedback":"x"}`, false},
		{"objeto vacío", `{}`, false},
		{"veredicto fuera de la lista", `{"verdict":"partial"}`, false},
		{"veredicto inventado", `{"verdict":"maybe"}`, false},
		{"veredicto no es cadena", `{"verdict":1}`, false},
		{"no es objeto", `["correct"]`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CriterionVerdictSchema.Validate(json.RawMessage(c.raw))
			if c.ok && err != nil {
				t.Fatalf("se esperaba válida, salió %v", err)
			}
			if !c.ok && !errors.Is(err, ErrInvalidOutput) {
				t.Fatalf("se esperaba ErrInvalidOutput, salió %v", err)
			}
		})
	}
}

func TestValidateVerdictWith_CriterionAcceptsVerdictOnly(t *testing.T) {
	for _, v := range []Verdict{VerdictCorrect, VerdictIncorrect} {
		res, err := ValidateVerdictWith(ReviewResult{Verdict: v, Raw: json.RawMessage(`{"verdict":"` + string(v) + `"}`)},
			CriterionVerdictSchema, BinaryVerdicts)
		if err != nil || res.Verdict != v {
			t.Fatalf("veredicto %q debe ser válido: %v", v, err)
		}
	}
	res, err := ValidateVerdictWith(ReviewResult{Verdict: VerdictCorrect, Score: 1, Feedback: "bien",
		Raw: json.RawMessage(`{"verdict":"correct","score":1,"feedback":"bien"}`)}, CriterionVerdictSchema, BinaryVerdicts)
	if err != nil || res.Verdict != VerdictCorrect {
		t.Fatalf("las tres claves deben seguir valiendo: %v", err)
	}
	for name, out := range map[string]ReviewResult{
		"sin verdict":            {Score: 1, Feedback: "x", Raw: json.RawMessage(`{"score":1,"feedback":"x"}`)},
		"con partial":            {Verdict: VerdictPartial, Raw: json.RawMessage(`{"verdict":"partial"}`)},
		"veredicto no es cadena": {Raw: json.RawMessage(`{"verdict":1}`)},
	} {
		if _, err := ValidateVerdictWith(out, CriterionVerdictSchema, BinaryVerdicts); !errors.Is(err, ErrInvalidOutput) {
			t.Fatalf("%s: se esperaba ErrInvalidOutput, salió %v", name, err)
		}
	}
}

func TestValidateVerdictOutput_StillRequiresThreeKeys(t *testing.T) {
	verdictOnly := ReviewResult{Verdict: VerdictCorrect, Raw: json.RawMessage(`{"verdict":"correct"}`)}
	for name, allowed := range map[string][]Verdict{
		"par binario":           BinaryVerdicts,
		"juicio global abierto": ReviewVerdicts(QuestionTypeOpenEnded),
	} {
		if _, err := ValidateVerdictOutput(verdictOnly, allowed); !errors.Is(err, ErrInvalidOutput) {
			t.Fatalf("%s: el juicio y el par siguen exigiendo las tres claves: %v", name, err)
		}
	}
}
