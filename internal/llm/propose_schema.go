package llm

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/EduGoGroup/edugo-worker/internal/assessmentimport"
)

// El esquema de «preguntar» por tipo (HU-WORKER.5, D3). Con un tipo por llamada la forma
// de "correct_answer" es fija y Ollama puede forzarla al generar, como ya hace con los
// veredictos. Lleva lo que schemaNode no expresa (entero, mínimos y máximos de una
// lista), así que tiene su propio nodo. La validación de lo que vuelve sigue siendo la
// del contrato, en Go (materialpipeline.Consolidate): el esquema solo restringe la forma.

// proposeNode es el subconjunto de JSON Schema del esquema de «preguntar».
type proposeNode struct {
	Type       string       `json:"type"`
	Properties proposeProps `json:"properties,omitempty"`
	Required   []string     `json:"required,omitempty"`
	Enum       []string     `json:"enum,omitempty"`
	Items      *proposeNode `json:"items,omitempty"`
	MinItems   *int         `json:"minItems,omitempty"`
	MaxItems   *int         `json:"maxItems,omitempty"`
}

type proposeProp struct {
	Name string
	Node *proposeNode
}

// proposeProps conserva el orden de las propiedades al serializar: el modelo las escribe
// en ese orden.
type proposeProps []proposeProp

// MarshalJSON serializa las propiedades en el orden exacto del slice.
func (p proposeProps) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, prop := range p {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, err := json.Marshal(prop.Name)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(prop.Node)
		if err != nil {
			return nil, err
		}
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(v)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func intPtr(n int) *int { return &n }

func stringList(minItems, maxItems int) *proposeNode {
	return &proposeNode{Type: "array", Items: &proposeNode{Type: "string"}, MinItems: intPtr(minItems), MaxItems: intPtr(maxItems)}
}

// ProposeSchema devuelve el JSON Schema de la salida de «preguntar» para un tipo:
// {"candidates":[…]} con, como mucho, las preguntas que pide su prompt, cada una con
// las claves de su forma y en su orden. La abierta no lleva "options" ni
// "correct_answer". Un tipo desconocido es un error de programación del que llama.
func ProposeSchema(questionType string) (json.RawMessage, error) {
	spec, ok := proposeSpecs[questionType]
	if !ok {
		return nil, fmt.Errorf("tipo de pregunta sin esquema de «preguntar»: %q", questionType)
	}

	props := proposeProps{
		{Name: "version", Node: &proposeNode{Type: "integer"}},
		{Name: "question_type", Node: &proposeNode{Type: "string", Enum: []string{questionType}}},
		{Name: "question_text", Node: &proposeNode{Type: "string"}},
	}
	required := []string{"version", "question_type", "question_text"}
	if spec.options {
		props = append(props, proposeProp{Name: "options", Node: stringList(2, 5)})
		required = append(required, "options")
	}
	if spec.answer {
		answer := &proposeNode{Type: "string"}
		switch {
		case spec.multiple:
			answer = stringList(2, 4)
		case questionType == assessmentimport.QuestionTypeTrueFalse:
			answer = &proposeNode{Type: "string", Enum: []string{"true", "false"}}
		}
		props = append(props, proposeProp{Name: "correct_answer", Node: answer})
		required = append(required, "correct_answer")
	}
	props = append(props,
		proposeProp{Name: "explanation", Node: &proposeNode{Type: "string"}},
		proposeProp{Name: "source_ideas", Node: stringList(1, 3)},
	)
	required = append(required, "explanation", "source_ideas")

	root := proposeNode{
		Type: "object",
		Properties: proposeProps{{Name: "candidates", Node: &proposeNode{
			Type:     "array",
			Items:    &proposeNode{Type: "object", Properties: props, Required: required},
			MaxItems: intPtr(spec.max),
		}}},
		Required: []string{"candidates"},
	}
	return json.Marshal(root)
}
