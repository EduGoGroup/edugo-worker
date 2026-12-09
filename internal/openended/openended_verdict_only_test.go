package openended

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
)

func TestGrade_AcceptsVerdictOnlyOutputs(t *testing.T) {
	const wantFormat = `{"type":"object","properties":{"verdict":{"type":"string","enum":["correct","incorrect"]}},"required":["verdict"]}`

	// 1 extracción + 3 criterios con solo {"verdict":...}, sin score ni feedback.
	responses := []string{
		`{"ideas":["usa la luz del sol","produce oxígeno"]}`,
		`{"verdict":"correct"}`,
		`{"verdict":"incorrect"}`,
		`{"verdict":"correct"}`,
	}

	type capturedReq struct {
		Format json.RawMessage `json:"format"`
	}

	var (
		mu       sync.Mutex
		captured []capturedReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("leyendo petición: %v", err)
		}
		var req capturedReq
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("parseando petición: %v", err)
		}
		mu.Lock()
		idx := len(captured)
		captured = append(captured, req)
		mu.Unlock()

		if idx >= len(responses) {
			t.Errorf("llamada inesperada #%d", idx)
			http.Error(w, "llamada inesperada", http.StatusInternalServerError)
			return
		}
		out, _ := json.Marshal(struct {
			Response string `json:"response"`
			Done     bool   `json:"done"`
		}{Response: responses[idx], Done: true})
		_, _ = w.Write(out)
	}))
	defer srv.Close()

	p := ollama.New(ollama.Config{BaseURL: srv.URL, Model: "m", Temperature: 0})
	in := GradeInput{
		QuestionText:   "Explica el proceso de la fotosíntesis.",
		ExpectedAnswer: "Las plantas usan luz solar y clorofila para producir glucosa y oxígeno.",
		StudentAnswer:  "Las plantas usan la luz del sol para producir oxígeno.",
		Criteria: []string{
			"Menciona la luz solar",
			"Menciona la clorofila",
			"Menciona el oxígeno",
		},
		Language: "es",
	}

	res, err := Grade(context.Background(), providerSteps{p}, in)
	if err != nil {
		t.Fatalf("Grade falló con salidas solo verdict: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 4 {
		t.Fatalf("se esperaban 4 peticiones (sin reintentos), hubo %d", len(captured))
	}
	for _, idx := range []int{1, 2, 3} {
		if got := string(captured[idx].Format); got != wantFormat {
			t.Errorf("criterio #%d format distinto:\n got: %s\nwant: %s", idx, got, wantFormat)
		}
	}

	wantScore := 0.3 + 0.4*(2.0/3.0)
	const wantFeedback = "Respuesta parcial: cumple 2 de 3 criterios. Faltó: Menciona la clorofila."
	if res.Verdict != llm.VerdictPartial {
		t.Errorf("veredicto = %q, esperaba %q", res.Verdict, llm.VerdictPartial)
	}
	if math.Abs(res.Score-wantScore) > 1e-9 {
		t.Errorf("nota = %.6f, esperaba %.6f", res.Score, wantScore)
	}
	if res.Feedback != wantFeedback {
		t.Errorf("comentario = %q, esperaba %q", res.Feedback, wantFeedback)
	}
	if res.Ideas != llm.IdeasUsed {
		t.Errorf("ideas = %q, esperaba %q", res.Ideas, llm.IdeasUsed)
	}
}
