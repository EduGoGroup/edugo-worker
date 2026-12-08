package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// schemaDoc is the part of a JSON Schema these tests read.
type schemaDoc struct {
	Type       string               `json:"type"`
	Properties map[string]schemaDoc `json:"properties"`
	Required   []string             `json:"required"`
	Enum       []string             `json:"enum"`
	Items      *schemaDoc           `json:"items"`
	MinItems   *int                 `json:"minItems"`
	MaxItems   *int                 `json:"maxItems"`
}

func candidateSchema(t *testing.T, questionType string) (schemaDoc, string) {
	t.Helper()
	raw, err := ProposeSchema(questionType)
	if err != nil {
		t.Fatalf("%s: %v", questionType, err)
	}
	var root schemaDoc
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("%s: the schema is not JSON: %v", questionType, err)
	}
	list := root.Properties["candidates"]
	if root.Type != "object" || strings.Join(root.Required, ",") != "candidates" || list.Type != "array" || list.Items == nil {
		t.Fatalf("%s: the root is not {candidates:[…]}: %s", questionType, raw)
	}
	if list.MaxItems == nil || *list.MaxItems != ProposeMaxQuestions(questionType) {
		t.Errorf("%s: maxItems %v, want %d", questionType, list.MaxItems, ProposeMaxQuestions(questionType))
	}
	return *list.Items, string(raw)
}

// The keys of each type, in their order, and all of them required.
func TestProposeSchema_KeysPerType(t *testing.T) {
	want := map[string]string{
		"multiple_choice": "version,question_type,question_text,options,correct_answer,explanation,source_ideas",
		"multiple_select": "version,question_type,question_text,options,correct_answer,explanation,source_ideas",
		"true_false":      "version,question_type,question_text,correct_answer,explanation,source_ideas",
		"short_answer":    "version,question_type,question_text,correct_answer,explanation,source_ideas",
		"open_ended":      "version,question_type,question_text,explanation,source_ideas",
	}
	for qt, keys := range want {
		item, raw := candidateSchema(t, qt)
		if got := strings.Join(item.Required, ","); got != keys {
			t.Errorf("%s: required %s, want %s", qt, got, keys)
		}
		// Key order in the serialized schema is the order the model writes them.
		last := -1
		for _, k := range strings.Split(keys, ",") {
			i := strings.Index(raw, `"`+k+`":{`)
			if i < last {
				t.Errorf("%s: key %s out of order", qt, k)
			}
			last = i
		}
		if qtEnum := item.Properties["question_type"].Enum; len(qtEnum) != 1 || qtEnum[0] != qt {
			t.Errorf("%s: question_type enum %v", qt, qtEnum)
		}
		if item.Properties["version"].Type != "integer" {
			t.Errorf("%s: version is %q", qt, item.Properties["version"].Type)
		}
	}
}

// correct_answer has the shape of its type; the open-ended has none.
func TestProposeSchema_CorrectAnswerShape(t *testing.T) {
	mc, _ := candidateSchema(t, "multiple_choice")
	if a := mc.Properties["correct_answer"]; a.Type != "string" || len(a.Enum) != 0 {
		t.Errorf("multiple_choice: %+v", a)
	}
	ms, _ := candidateSchema(t, "multiple_select")
	if a := ms.Properties["correct_answer"]; a.Type != "array" || a.Items == nil || a.Items.Type != "string" || *a.MinItems != 2 {
		t.Errorf("multiple_select: %+v", a)
	}
	tf, _ := candidateSchema(t, "true_false")
	if a := tf.Properties["correct_answer"]; a.Type != "string" || strings.Join(a.Enum, ",") != "true,false" {
		t.Errorf("true_false: %+v", a)
	}
	sa, _ := candidateSchema(t, "short_answer")
	if a := sa.Properties["correct_answer"]; a.Type != "string" {
		t.Errorf("short_answer: %+v", a)
	}
	oe, _ := candidateSchema(t, "open_ended")
	if _, ok := oe.Properties["correct_answer"]; ok {
		t.Error("open_ended carries correct_answer")
	}
	if _, ok := oe.Properties["options"]; ok {
		t.Error("open_ended carries options")
	}
	for _, qt := range []string{"multiple_choice", "multiple_select"} {
		item, _ := candidateSchema(t, qt)
		if o := item.Properties["options"]; o.Type != "array" || *o.MinItems != 2 {
			t.Errorf("%s options: %+v", qt, o)
		}
	}
}

// Every example the prompt shows fits the schema of its type (by its keys).
func TestProposeSchema_ExamplesFit(t *testing.T) {
	for _, qt := range ProposeQuestionTypes() {
		item, _ := candidateSchema(t, qt)
		var ex map[string]any
		if err := json.Unmarshal([]byte(proposeSpecs[qt].example), &ex); err != nil {
			t.Fatal(err)
		}
		for _, k := range item.Required {
			if _, ok := ex[k]; !ok {
				t.Errorf("%s: the example lacks %q", qt, k)
			}
		}
		for k := range ex {
			if _, ok := item.Properties[k]; !ok {
				t.Errorf("%s: the example has %q, which the schema does not", qt, k)
			}
		}
	}
}

func TestProposeSchema_UnknownType(t *testing.T) {
	if _, err := ProposeSchema("essay"); err == nil {
		t.Error("an unknown type has a schema")
	}
}
