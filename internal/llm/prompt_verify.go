package llm

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/EduGoGroup/edugo-worker/internal/assessmentimport"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// El verificador de candidatas (HU-WORKER.5, D2, R-120): después del consolidador en Go,
// UNA inferencia por candidata que decide si la respuesta marcada sale de las ideas del
// trozo. Devuelve solo un veredicto de dos valores.

// VerifyVerdict es el veredicto del verificador.
type VerifyVerdict string

const (
	// VerifySupported: la respuesta marcada (o la rúbrica, en la abierta) sale de las ideas.
	VerifySupported VerifyVerdict = "supported"
	// VerifyUnsupported: no sale de las ideas, las contradice o hay otra opción correcta.
	VerifyUnsupported VerifyVerdict = "unsupported"
)

// VerifyCandidateRequest es la entrada de UNA llamada del verificador: las ideas del
// trozo y una sola candidata, que ya cumplió el contrato.
type VerifyCandidateRequest struct {
	// Ideas son las ideas del trozo (principales y secundarias) de las que salió la candidata.
	Ideas []string
	// Candidate es la candidata a verificar.
	Candidate materialpipeline.CandidatePayloadV1
	// Language del contenido (default "es").
	Language string
	// Temperature, si != nil, fuerza la temperatura solo en esta llamada (el reintento de
	// una salida inválida). nil = la temperatura del proveedor.
	Temperature *float64
}

// VerifySchema es el esquema de la salida del verificador: {"verdict": …} y nada más.
var VerifySchema = OutputSchema{root: schemaNode{
	Type: "object",
	Properties: schemaProps{
		{Name: "verdict", Node: &schemaNode{Type: "string", Enum: []string{string(VerifySupported), string(VerifyUnsupported)}}},
	},
	Required: []string{"verdict"},
}}

// BuildVerifyCandidatePrompt arma el prompt del verificador: las ideas del trozo, el
// enunciado, las opciones y la respuesta marcada de UNA candidata (en la abierta, su
// rúbrica). Las reglas delante y los datos detrás.
func BuildVerifyCandidatePrompt(req VerifyCandidateRequest) string {
	lang := req.Language
	if lang == "" {
		lang = "es"
	}
	c := req.Candidate
	open := c.QuestionType == assessmentimport.QuestionTypeOpenEnded

	var b strings.Builder
	b.WriteString("Eres un verificador de preguntas de evaluación. Decides si la RESPUESTA MARCADA de UNA pregunta sale de las IDEAS de un material.\n\n")

	b.WriteString(prepOutputRule)
	b.WriteString("- Forma exacta: {\"verdict\":\"supported|unsupported\"}.\n")
	b.WriteString("- \"supported\": las ideas permiten responder la pregunta y la respuesta marcada es la correcta según ellas.\n")
	b.WriteString("- \"unsupported\": la respuesta marcada no sale de las ideas, las contradice, o la pregunta no se puede responder con ellas.\n")
	if len(c.Options) > 0 {
		b.WriteString("- Con opciones: también es \"unsupported\" si, según las ideas, alguna opción NO marcada también es correcta o alguna marcada es incorrecta.\n")
	}
	if open {
		b.WriteString("- Pregunta abierta: juzga la RÚBRICA. Es \"supported\" si lo que pide la rúbrica sale de las ideas y responde la pregunta.\n")
	}
	b.WriteString("- No juzgues el estilo ni la dificultad: solo si la respuesta sale de las ideas.\n\n")

	b.WriteString(prepAntiInjection)
	b.WriteString("\n")

	fmt.Fprintf(&b, "IDIOMA del contenido: %q.\n\n", lang)
	b.WriteString("IDEAS DEL MATERIAL:\n")
	for _, idea := range req.Ideas {
		if s := strings.TrimSpace(idea); s != "" {
			b.WriteString("- " + s + "\n")
		}
	}
	b.WriteString("\nPREGUNTA (" + c.QuestionType + "):\n<<<\n" + strings.TrimSpace(c.QuestionText) + "\n>>>\n")
	if len(c.Options) > 0 {
		b.WriteString("\nOPCIONES:\n")
		for _, opt := range c.Options {
			b.WriteString("- " + opt + "\n")
		}
	}
	if open {
		b.WriteString("\nRÚBRICA:\n" + strings.TrimSpace(c.Explanation) + "\n")
	} else {
		b.WriteString("\nRESPUESTA MARCADA COMO CORRECTA:\n" + markedAnswer(c.CorrectAnswer) + "\n")
	}
	b.WriteString("\nResponde AHORA solo con el objeto JSON, empezando por {\"verdict\": y sin ninguna clave envolvente:\n")
	return b.String()
}

// markedAnswer escribe la respuesta marcada: una por línea si es un arreglo (selección
// múltiple), o el texto tal cual; "true"/"false" se dicen en palabras.
func markedAnswer(raw json.RawMessage) string {
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		lines := make([]string, len(list))
		for i, s := range list {
			lines[i] = "- " + s
		}
		return strings.Join(lines, "\n")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true":
			return "verdadero"
		case "false":
			return "falso"
		}
		return s
	}
	return string(raw)
}

// DecodeVerifyOutput aísla el objeto JSON de la salida, lo revalida contra VerifySchema
// y devuelve el veredicto. Una salida sin objeto JSON o fuera de esquema es un error de
// calidad (ErrInvalidOutput envuelve ErrLLMQuality).
func DecodeVerifyOutput(out string) (VerifyVerdict, error) {
	raw, err := ExtractJSON(out)
	if err != nil {
		return "", fmt.Errorf("%w: respuesta del verificador no parseable: %v", ErrInvalidOutput, err)
	}
	if err := VerifySchema.Validate(raw); err != nil {
		return "", err
	}
	var parsed struct {
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("%w: respuesta del verificador no parseable: %v", ErrInvalidOutput, err)
	}
	return VerifyVerdict(strings.ToLower(strings.TrimSpace(parsed.Verdict))), nil
}
