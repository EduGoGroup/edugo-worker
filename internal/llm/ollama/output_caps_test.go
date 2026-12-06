package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

func TestGenerate_LengthCutIsQuality(t *testing.T) {
	ctx := context.Background()
	truncated := `{"verdict":"cor`
	validA1 := `{"version":1,"chunk_topic":"t","summary":"s"}`

	cases := []struct {
		name      string
		evalCount int
		wantCap   string
		onCall    int
		run       func(p *Provider) error
	}{
		{
			name: "ReviewAnswer", evalCount: 256, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer})
				return err
			},
		},
		{
			name: "JudgePairEquivalence", evalCount: 256, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{})
				return err
			},
		},
		{
			name: "CheckCriterion", evalCount: 256, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{})
				return err
			},
		},
		{
			name: "ExtractIdeas", evalCount: 256, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.ExtractIdeas(ctx, llm.ExtractIdeasRequest{})
				return err
			},
		},
		{
			name: "ScoreRelevance", evalCount: 256, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.ScoreRelevance(ctx, llm.RelevanceRequest{})
				return err
			},
		},
		{
			name: "DigestChunk_A1", evalCount: 512, wantCap: "512",
			run: func(p *Provider) error {
				_, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x"})
				return err
			},
		},
		{
			name: "DigestChunk_A2", evalCount: 768, wantCap: "768", onCall: 2,
			run: func(p *Provider) error {
				_, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x"})
				return err
			},
		},
		{
			name: "ProposeCandidates", evalCount: 1024, wantCap: "1024",
			run: func(p *Provider) error {
				_, err := p.ProposeCandidates(ctx, llm.ProposeCandidatesInput{})
				return err
			},
		},
		{
			name: "PrepareQuestion", evalCount: 900,
			run: func(p *Provider) error {
				_, err := p.PrepareQuestion(ctx, llm.PrepRequest{})
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				call := int(n.Add(1))
				if tc.onCall > 0 && call < tc.onCall {
					_ = json.NewEncoder(w).Encode(generateResponse{
						Response:        validA1,
						Done:            true,
						generateMetrics: generateMetrics{DoneReason: "stop", EvalCount: 40},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(generateResponse{
					Response:        truncated,
					Done:            true,
					generateMetrics: generateMetrics{DoneReason: "length", EvalCount: tc.evalCount},
				})
			}))
			defer srv.Close()

			err := tc.run(New(Config{BaseURL: srv.URL, Model: "m"}))
			if err == nil {
				t.Fatal("se esperaba error al cortar por longitud")
			}
			if !errors.Is(err, ErrOutputCapped) {
				t.Errorf("se esperaba ErrOutputCapped, salió: %v", err)
			}
			if !errors.Is(err, llm.ErrLLMQuality) {
				t.Errorf("se esperaba llm.ErrLLMQuality, salió: %v", err)
			}
			if tc.wantCap != "" && !strings.Contains(err.Error(), tc.wantCap) {
				t.Errorf("el error debe incluir el tope %s: %v", tc.wantCap, err)
			}
		})
	}
}

func TestGenerate_LengthCutWithClosedJSONIsDiscarded(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(generateResponse{
			Response:        universalModelOutput,
			Done:            true,
			generateMetrics: generateMetrics{DoneReason: "length", EvalCount: 256},
		})
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, Model: "m"})

	calls := []struct {
		name string
		run  func() error
	}{
		{"ReviewAnswer", func() error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer})
			return err
		}},
		{"ProposeCandidates", func() error {
			_, err := p.ProposeCandidates(ctx, llm.ProposeCandidatesInput{})
			return err
		}},
		{"PrepareQuestion", func() error {
			_, err := p.PrepareQuestion(ctx, llm.PrepRequest{})
			return err
		}},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			err := c.run()
			if !errors.Is(err, ErrOutputCapped) || !errors.Is(err, llm.ErrLLMQuality) {
				t.Fatalf("un JSON cerrado con done_reason=length se descarta como calidad, salió: %v", err)
			}
		})
	}
}

func TestGenerate_StopReasonAsToday(t *testing.T) {
	ctx := context.Background()
	for _, reason := range []string{"stop", ""} {
		name := reason
		if name == "" {
			name = "absent"
		}
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(generateResponse{
					Response:        universalModelOutput,
					Done:            true,
					generateMetrics: generateMetrics{DoneReason: reason, EvalCount: 18},
				})
			}))
			defer srv.Close()
			p := New(Config{BaseURL: srv.URL, Model: "m"})

			if res, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer}); err != nil || res.Verdict != llm.VerdictCorrect {
				t.Fatalf("ReviewAnswer con done_reason=%q: res=%+v err=%v", reason, res, err)
			}
			if ideas, err := p.ExtractIdeas(ctx, llm.ExtractIdeasRequest{}); err != nil || len(ideas) != 1 {
				t.Fatalf("ExtractIdeas con done_reason=%q: ideas=%v err=%v", reason, ideas, err)
			}
		})
	}
}

func TestGenerate_EachCallSendsItsCap(t *testing.T) {
	var bodies []map[string]any
	response := `{"category":"central",` + strings.TrimPrefix(universalModelOutput, "{")
	srv := capturingServer(t, response, &bodies)
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, Model: "m"})
	ctx := context.Background()
	retry := llm.InvalidOutputRetryTemperature

	cases := []struct {
		name    string
		wantCap *int
		run     func() error
	}{
		{"generate_assessment", nil, func() error {
			_, err := p.GenerateAssessment(ctx, llm.MaterialInput{}, llm.GenerationParams{})
			return err
		}},
		{"prepare_question", nil, func() error {
			_, err := p.PrepareQuestion(ctx, llm.PrepRequest{})
			return err
		}},
		{"prepare_question_retry", nil, func() error {
			_, err := p.PrepareQuestion(ctx, llm.PrepRequest{Temperature: &retry})
			return err
		}},
		{"review_answer", intPtr(outputCapReview), func() error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer})
			return err
		}},
		{"review_answer_retry", intPtr(outputCapReview), func() error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer, Temperature: &retry})
			return err
		}},
		{"judge_pair", intPtr(outputCapPairJudge), func() error {
			_, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{})
			return err
		}},
		{"judge_pair_retry", intPtr(outputCapPairJudge), func() error {
			_, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{Temperature: &retry})
			return err
		}},
		{"check_criterion", intPtr(outputCapCriterion), func() error {
			_, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{})
			return err
		}},
		{"check_criterion_retry", intPtr(outputCapCriterion), func() error {
			_, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{Temperature: &retry})
			return err
		}},
		{"extract_ideas", intPtr(outputCapExtractIdeas), func() error {
			_, err := p.ExtractIdeas(ctx, llm.ExtractIdeasRequest{})
			return err
		}},
		{"score_relevance", intPtr(outputCapRelevance), func() error {
			_, err := p.ScoreRelevance(ctx, llm.RelevanceRequest{})
			return err
		}},
		{"propose_candidates", intPtr(outputCapPropose), func() error {
			_, err := p.ProposeCandidates(ctx, llm.ProposeCandidatesInput{})
			return err
		}},
		{"propose_candidates_retry", intPtr(outputCapPropose), func() error {
			_, err := p.ProposeCandidates(ctx, llm.ProposeCandidatesInput{Temperature: &retry})
			return err
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(bodies)
			if err := tc.run(); err != nil {
				t.Fatalf("error inesperado: %v", err)
			}
			if len(bodies) != before+1 {
				t.Fatalf("se esperaba 1 petición, hubo %d", len(bodies)-before)
			}
			opts := bodies[before]["options"].(map[string]any)
			rawCap, hasCap := opts["num_predict"]
			if tc.wantCap == nil {
				if hasCap {
					t.Fatalf("no debía enviar num_predict, envió %v", rawCap)
				}
				return
			}
			if !hasCap || rawCap != float64(*tc.wantCap) {
				t.Fatalf("num_predict = %v, se esperaba %d", rawCap, *tc.wantCap)
			}
		})
	}

	for _, temp := range []*float64{nil, &retry} {
		before := len(bodies)
		if _, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x", Temperature: temp}); err != nil {
			t.Fatalf("DigestChunk: %v", err)
		}
		if len(bodies) != before+2 {
			t.Fatalf("DigestChunk debía abrir 2 peticiones, abrió %d", len(bodies)-before)
		}
		optsA1 := bodies[before]["options"].(map[string]any)
		optsA2 := bodies[before+1]["options"].(map[string]any)
		if optsA1["num_predict"] != float64(outputCapDigestSummary) {
			t.Errorf("DigestChunk A1 (temp=%v): num_predict = %v, se esperaba %d", temp, optsA1["num_predict"], outputCapDigestSummary)
		}
		if optsA2["num_predict"] != float64(outputCapDigestIdeas) {
			t.Errorf("DigestChunk A2 (temp=%v): num_predict = %v, se esperaba %d", temp, optsA2["num_predict"], outputCapDigestIdeas)
		}
	}
}

func TestGenerate_ReviewBodiesOnlyGainNumPredict(t *testing.T) {
	got := captureRequests(t, nil, 0)
	golden := readGolden(t)
	goldenByName := map[string]string{}
	for _, g := range golden {
		goldenByName[g.Name] = g.Body
	}

	wantCaps := map[string]float64{
		"review_answer_short": float64(outputCapReview),
		"review_answer_open":  float64(outputCapReview),
		"review_answer_retry": float64(outputCapReview),
		"judge_pair":          float64(outputCapPairJudge),
		"check_criterion":     float64(outputCapCriterion),
		"extract_ideas":       float64(outputCapExtractIdeas),
	}

	seen := 0
	for _, req := range got {
		wantCap, ok := wantCaps[req.Name]
		if !ok {
			continue
		}
		seen++
		var gotBody, goldenBody map[string]any
		if err := json.Unmarshal([]byte(req.Body), &gotBody); err != nil {
			t.Fatalf("%s: JSON inválido: %v", req.Name, err)
		}
		if err := json.Unmarshal([]byte(goldenByName[req.Name]), &goldenBody); err != nil {
			t.Fatalf("%s golden: JSON inválido: %v", req.Name, err)
		}
		gotOpts := gotBody["options"].(map[string]any)
		if gotOpts["num_predict"] != wantCap || len(gotOpts) != 2 {
			t.Errorf("%s: options=%v (se esperaba solo temperature y num_predict=%v)", req.Name, gotOpts, wantCap)
		}
		delete(gotOpts, "num_predict")
		if goldenOpts, ok := goldenBody["options"].(map[string]any); ok {
			delete(goldenOpts, "num_predict")
		}
		if !reflect.DeepEqual(gotBody, goldenBody) {
			t.Errorf("%s: quitado options.num_predict, el cuerpo difiere del dorado", req.Name)
		}
	}
	if seen != len(wantCaps) {
		t.Fatalf("se comprobaron %d peticiones de revisión, se esperaban %d", seen, len(wantCaps))
	}

	// Los reintentos de par y criterio también ganan solo num_predict además de temperature.
	var retryBodies []map[string]any
	srv := capturingServer(t, universalModelOutput, &retryBodies)
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, Model: "m"})
	retry := llm.InvalidOutputRetryTemperature
	if _, err := p.JudgePairEquivalence(context.Background(), llm.PairEquivalenceRequest{Temperature: &retry}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CheckCriterion(context.Background(), llm.CriterionCheckRequest{Temperature: &retry}); err != nil {
		t.Fatal(err)
	}
	for i, wantCap := range []float64{float64(outputCapPairJudge), float64(outputCapCriterion)} {
		opts := retryBodies[i]["options"].(map[string]any)
		if len(opts) != 2 || opts["temperature"] != retry || opts["num_predict"] != wantCap {
			t.Errorf("reintento revisión %d: options=%v (se espera temperature=%v, num_predict=%v)", i, opts, retry, wantCap)
		}
	}
}

func TestCallVerdict_LengthCutRetriesOnce(t *testing.T) {
	ctx := context.Background()

	t.Run("corte y luego válido", func(t *testing.T) {
		var calls []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			calls = append(calls, body)
			if len(calls) == 1 {
				_ = json.NewEncoder(w).Encode(generateResponse{
					Response:        `{"verdict":"cor`,
					Done:            true,
					generateMetrics: generateMetrics{DoneReason: "length", EvalCount: outputCapReview},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(generateResponse{
				Response:        `{"verdict":"correct","score":1,"feedback":"ok"}`,
				Done:            true,
				generateMetrics: generateMetrics{DoneReason: "stop", EvalCount: 20},
			})
		}))
		defer srv.Close()

		p := New(Config{BaseURL: srv.URL, Model: "m"})
		res, err := llm.CallVerdict(ctx, llm.BinaryVerdicts, func(ctx context.Context, temp *float64) (llm.ReviewResult, error) {
			return p.ReviewAnswer(ctx, llm.ReviewRequest{
				QuestionType: llm.QuestionTypeShortAnswer,
				Temperature:  temp,
			})
		})
		if err != nil {
			t.Fatalf("el reintento válido debía pasar: %v", err)
		}
		if res.Verdict != llm.VerdictCorrect {
			t.Errorf("verdict = %q, want correct", res.Verdict)
		}
		if len(calls) != 2 {
			t.Fatalf("se esperaban 2 llamadas, hubo %d", len(calls))
		}
		opts1 := calls[0]["options"].(map[string]any)
		opts2 := calls[1]["options"].(map[string]any)
		if opts1["temperature"] != float64(0) || opts1["num_predict"] != float64(outputCapReview) || opts1["seed"] != nil {
			t.Errorf("llamada 1 inesperada: %v", opts1)
		}
		if opts2["temperature"] != llm.InvalidOutputRetryTemperature || opts2["num_predict"] != float64(outputCapReview) || opts2["seed"] != nil {
			t.Errorf("llamada 2 inesperada: %v", opts2)
		}
	})

	t.Run("dos cortes", func(t *testing.T) {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n.Add(1)
			_ = json.NewEncoder(w).Encode(generateResponse{
				Response:        `{"verdict":"cor`,
				Done:            true,
				generateMetrics: generateMetrics{DoneReason: "length", EvalCount: outputCapReview},
			})
		}))
		defer srv.Close()

		p := New(Config{BaseURL: srv.URL, Model: "m"})
		_, err := llm.CallVerdict(ctx, llm.BinaryVerdicts, func(ctx context.Context, temp *float64) (llm.ReviewResult, error) {
			return p.ReviewAnswer(ctx, llm.ReviewRequest{
				QuestionType: llm.QuestionTypeShortAnswer,
				Temperature:  temp,
			})
		})
		if !errors.Is(err, llm.ErrInvalidOutput) {
			t.Fatalf("dos cortes debían devolver llm.ErrInvalidOutput, salió: %v", err)
		}
		if got := n.Load(); got != 2 {
			t.Fatalf("se esperaban exactamente 2 llamadas, hubo %d", got)
		}
	})
}

func intPtr(v int) *int {
	return &v
}

var _ = materialpipeline.ChunkArtifactsV1{}
