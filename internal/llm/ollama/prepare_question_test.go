package ollama

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// An output without a JSON object is the model's fault: PrepareQuestion wraps the
// extraction error with llm.ErrLLMQuality so the flow retries it as quality (debt 184).
// The sentinel lives in the provider, only on this call (minor 1 of HU-WORKER.3).
func TestPrepareQuestion_BrokenJSONIsQuality(t *testing.T) {
	for name, text := range map[string]string{
		"sin objeto":      "no pude preparar la pregunta",
		"objeto sin cerr": `{"version":1,"question_type":"open_ended"`,
	} {
		var bodies []map[string]any
		srv := capturingServer(t, text, &bodies)
		p := New(Config{BaseURL: srv.URL, Model: "m"})
		raw, err := p.PrepareQuestion(context.Background(), llm.PrepRequest{QuestionType: llm.QuestionTypeOpenEnded})
		srv.Close()
		if err == nil {
			t.Fatalf("%s: se esperaba error, salió %s", name, raw)
		}
		if !errors.Is(err, llm.ErrLLMQuality) {
			t.Errorf("%s: se esperaba llm.ErrLLMQuality, salió %v", name, err)
		}
		if !strings.Contains(err.Error(), "JSON") {
			t.Errorf("%s: el error conserva el texto de la extracción: %v", name, err)
		}
		if c := NewTranslator(nil, nil).Cause(context.Background(), err); c != "quality" {
			t.Errorf("%s: el traductor da %q, se esperaba quality", name, c)
		}
	}
}

// A valid object still comes back as is.
func TestPrepareQuestion_ValidObjectPasses(t *testing.T) {
	var bodies []map[string]any
	srv := capturingServer(t, `{"version":1}`, &bodies)
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, Model: "m"})
	raw, err := p.PrepareQuestion(context.Background(), llm.PrepRequest{})
	if err != nil || string(raw) != `{"version":1}` {
		t.Fatalf("raw %s, err %v", raw, err)
	}
}
