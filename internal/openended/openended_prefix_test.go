package openended

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
)

func longestCommonPrefix(a, b string) string {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return a[:i]
}

func TestGrade_CriterionPromptsSharePrefix(t *testing.T) {
	responses := []string{
		`{"ideas":["menciona la luz solar","menciona la clorofila"]}`,
		`{"verdict":"correct","score":1,"feedback":"cumple luz"}`,
		`{"verdict":"partial","score":0.5,"feedback":"salida inválida para forzar reintento"}`,
		`{"verdict":"incorrect","score":0,"feedback":"no cumple clorofila"}`,
		`{"verdict":"correct","score":1,"feedback":"cumple oxígeno"}`,
	}

	type capturedBody struct {
		Prompt  string          `json:"prompt"`
		Format  json.RawMessage `json:"format"`
		Options struct {
			Temperature float64 `json:"temperature"`
		} `json:"options"`
	}

	var (
		mu       sync.Mutex
		captured []capturedBody
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("leyendo petición: %v", err)
		}
		var body capturedBody
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("parseando petición: %v", err)
		}
		mu.Lock()
		idx := len(captured)
		captured = append(captured, body)
		mu.Unlock()

		if idx >= len(responses) {
			t.Fatalf("llamada inesperada #%d", idx)
		}
		respJSON, _ := json.Marshal(struct {
			Response string `json:"response"`
			Done     bool   `json:"done"`
		}{Response: responses[idx], Done: true})
		_, _ = w.Write(respJSON)
	}))
	defer srv.Close()

	p := ollama.New(ollama.Config{BaseURL: srv.URL, Model: "m", Temperature: 0})
	in := GradeInput{
		QuestionText:   "Explica el proceso de la fotosíntesis.",
		ExpectedAnswer: "Las plantas usan luz solar y clorofila para producir glucosa y oxígeno.",
		StudentAnswer:  "Las plantas usan la luz solar para producir oxígeno.",
		Criteria: []string{
			"Aplica la función de la luz solar",
			"Describe el papel de la clorofila",
			"Explica la producción de oxígeno",
		},
		Language: "es",
	}

	res, err := Grade(context.Background(), providerSteps{p}, in)
	if err != nil {
		t.Fatalf("Grade falló: %v", err)
	}
	if res.Verdict != llm.VerdictPartial || res.Ideas != llm.IdeasUsed {
		t.Fatalf("resultado inesperado: %+v", res)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 5 {
		t.Fatalf("se esperaban 5 peticiones (1 extracción + 3 criterios + 1 reintento), hubo %d", len(captured))
	}

	// Los tres criterios distintos (llamadas 1, 2 y 4) comparten todo hasta el criterio.
	const boundary = "CRITERIO A COMPROBAR:\n"
	p1, p2, p3 := captured[1].Prompt, captured[2].Prompt, captured[4].Prompt
	lcp12 := longestCommonPrefix(p1, p2)
	lcp13 := longestCommonPrefix(p1, p3)
	if lcp12 != lcp13 {
		t.Fatalf("los prefijos comunes deberían coincidir:\n1-2 len=%d\n1-3 len=%d", len(lcp12), len(lcp13))
	}
	if !strings.HasSuffix(lcp12, boundary) {
		t.Fatalf("el prefijo común debe terminar en %q; terminó en %q", boundary, lcp12[max(0, len(lcp12)-80):])
	}
	for _, want := range []string{
		"REGLAS DE SALIDA",
		in.QuestionText,
		in.ExpectedAnswer,
		"- menciona la luz solar",
		"- menciona la clorofila",
		"<<<\n" + in.StudentAnswer + "\n>>>",
	} {
		if !strings.Contains(lcp12, want) {
			t.Errorf("el prefijo común no contiene %q", want)
		}
	}

	// El reintento del criterio 2 (llamada 3) repite exactamente el prompt de la llamada 2 a 0.3.
	if captured[3].Prompt != captured[2].Prompt {
		t.Errorf("el reintento debe repetir el prompt byte a byte")
	}
	if captured[2].Options.Temperature != 0 || captured[3].Options.Temperature != llm.InvalidOutputRetryTemperature {
		t.Errorf("temperaturas del reintento: base=%v retry=%v", captured[2].Options.Temperature, captured[3].Options.Temperature)
	}

	// Las cuatro llamadas de criterio llevan las ideas y el esquema con verdict primero.
	const wantFormatPrefix = `{"type":"object","properties":{"verdict":`
	for _, idx := range []int{1, 2, 3, 4} {
		if !strings.Contains(captured[idx].Prompt, "- menciona la luz solar") || !strings.Contains(captured[idx].Prompt, "- menciona la clorofila") {
			t.Errorf("llamada %d sin las ideas extraídas", idx)
		}
		if !strings.HasPrefix(string(captured[idx].Format), wantFormatPrefix) {
			t.Errorf("llamada %d sin verdict primero en format: %s", idx, captured[idx].Format)
		}
	}
}

// providerSteps runs the criterion-lane calls against a real provider the way the
// review policy rows do: check_criterion has 2 attempts, the 2nd at 0.3, and the verdict
// is revalidated against CriterionVerdictSchema; extract_ideas has 1 attempt and degrades.
// In production the engine does this (internal/flow/review); here it keeps the
// provider's bytes under test without importing the flow.
type providerSteps struct{ p llm.LLMProvider }

func (s providerSteps) ExtractIdeas(ctx context.Context, req llm.ExtractIdeasRequest) ([]string, bool, error) {
	ideas, err := s.p.ExtractIdeas(ctx, req)
	if err != nil {
		return nil, true, nil
	}
	return ideas, false, nil
}

func (s providerSteps) CheckCriterion(ctx context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	var err error
	for try := 1; try <= 2; try++ {
		if try == 2 {
			t := llm.InvalidOutputRetryTemperature
			req.Temperature = &t
		}
		var res llm.ReviewResult
		res, err = s.p.CheckCriterion(ctx, req)
		if err == nil {
			res, err = llm.ValidateVerdictWith(res, llm.CriterionVerdictSchema, llm.BinaryVerdicts)
		}
		if err == nil {
			return res, nil
		}
	}
	return llm.ReviewResult{}, err
}
