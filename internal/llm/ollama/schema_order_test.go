package ollama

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
)

func TestCheckCriterion_SendsVerdictFirst_OthersUnchanged(t *testing.T) {
	const (
		wantCriterionFormat = `{"type":"object","properties":{"verdict":{"type":"string","enum":["correct","incorrect"]},"score":{"type":"number"},"feedback":{"type":"string"}},"required":["verdict","score","feedback"]}`
		wantBinaryUnchanged = `{"type":"object","properties":{"feedback":{"type":"string"},"score":{"type":"number"},"verdict":{"type":"string","enum":["correct","incorrect"]}},"required":["verdict","score","feedback"]}`
		wantOpenUnchanged   = `{"type":"object","properties":{"feedback":{"type":"string"},"score":{"type":"number"},"verdict":{"type":"string","enum":["correct","partial","incorrect"]}},"required":["verdict","score","feedback"]}`
	)

	var (
		mu   sync.Mutex
		raws [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("leyendo cuerpo: %v", err)
		}
		mu.Lock()
		raws = append(raws, body)
		mu.Unlock()
		out, _ := json.Marshal(generateResponse{
			Response: `{"verdict":"correct","score":1,"feedback":"ok"}`,
			Done:     true,
		})
		_, _ = w.Write(out)
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, Model: "m"})
	ctx := context.Background()

	if _, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{
		QuestionText:   "¿Qué es la fotosíntesis?",
		ExpectedAnswer: "Proceso con luz solar.",
		Criterion:      "Menciona luz solar.",
		StudentAnswer:  "Usa luz del sol.",
		ExtractedIdeas: []string{"usa luz del sol"},
		Language:       "es",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReviewAnswer(ctx, llm.ReviewRequest{
		QuestionType:   llm.QuestionTypeShortAnswer,
		QuestionText:   "q",
		ExpectedAnswer: "e",
		StudentAnswer:  "s",
		Language:       "es",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReviewAnswer(ctx, llm.ReviewRequest{
		QuestionType:   llm.QuestionTypeOpenEnded,
		QuestionText:   "q",
		ExpectedAnswer: "e",
		StudentAnswer:  "s",
		Language:       "es",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{
		QuestionText: "q",
		Expected:     "a",
		Candidate:    "b",
		Language:     "es",
	}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(raws) != 4 {
		t.Fatalf("se esperaban 4 peticiones, hubo %d", len(raws))
	}

	type wireReq struct {
		Prompt string          `json:"prompt"`
		Format json.RawMessage `json:"format"`
	}
	extract := func(raw []byte) wireReq {
		t.Helper()
		var req wireReq
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatalf("deserializando petición cruda: %v", err)
		}
		return req
	}

	crit := extract(raws[0])
	if got := string(crit.Format); got != wantCriterionFormat {
		t.Errorf("CheckCriterion format:\n got: %s\nwant: %s", got, wantCriterionFormat)
	}
	idxStudent := strings.Index(crit.Prompt, "RESPUESTA DEL ALUMNO (texto a evaluar")
	idxCriterion := strings.Index(crit.Prompt, "CRITERIO A COMPROBAR:")
	if idxStudent < 0 || idxCriterion < 0 || idxStudent >= idxCriterion {
		t.Errorf("CheckCriterion prompt: el criterio debe ir después de la respuesta del alumno (student=%d, criterion=%d)", idxStudent, idxCriterion)
	}

	checks := []struct {
		name string
		raw  []byte
		want string
	}{
		{"ReviewAnswer short", raws[1], wantBinaryUnchanged},
		{"ReviewAnswer open", raws[2], wantOpenUnchanged},
		{"JudgePairEquivalence", raws[3], wantBinaryUnchanged},
	}
	for _, tc := range checks {
		got := string(extract(tc.raw).Format)
		if got != tc.want {
			t.Errorf("%s format cambió:\n got: %s\nwant: %s", tc.name, got, tc.want)
		}
	}
}
