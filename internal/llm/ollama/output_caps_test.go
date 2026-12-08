package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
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
			name: "ReviewAnswer", evalCount: 251, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer})
				return err
			},
		},
		{
			name: "JudgePairEquivalence", evalCount: 251, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{})
				return err
			},
		},
		{
			name: "CheckCriterion", evalCount: 251, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{})
				return err
			},
		},
		{
			name: "ExtractIdeas", evalCount: 251, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.ExtractIdeas(ctx, llm.ExtractIdeasRequest{})
				return err
			},
		},
		{
			name: "ScoreRelevance", evalCount: 251, wantCap: "256",
			run: func(p *Provider) error {
				_, err := p.ScoreRelevance(ctx, llm.RelevanceRequest{})
				return err
			},
		},
		{
			name: "DigestChunk_A1", evalCount: 507, wantCap: "512",
			run: func(p *Provider) error {
				_, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x"})
				return err
			},
		},
		{
			name: "DigestChunk_A2", evalCount: 763, wantCap: "768", onCall: 2,
			run: func(p *Provider) error {
				_, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x"})
				return err
			},
		},
		{
			name: "ProposeQuestions", evalCount: 1019, wantCap: "1024",
			run: func(p *Provider) error {
				_, err := p.ProposeQuestions(ctx, llm.ProposeQuestionsInput{QuestionType: "true_false"})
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
			wantEval := fmt.Sprintf("eval_count=%d", tc.evalCount)
			if !strings.Contains(err.Error(), wantEval) {
				t.Errorf("el error debe incluir %q: %v", wantEval, err)
			}
			if tc.wantCap != "" {
				wantTop := fmt.Sprintf("tope de %s tokens", tc.wantCap)
				if !strings.Contains(err.Error(), wantTop) {
					t.Errorf("el error debe incluir %q: %v", wantTop, err)
				}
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
		{"ProposeQuestions", func() error {
			_, err := p.ProposeQuestions(ctx, llm.ProposeQuestionsInput{QuestionType: "true_false"})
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
	}
	// The five calls of «preguntar» (HU-WORKER.5): each one, plain and retry, sends the
	// cap of its type.
	proposeCaps := map[string]int{
		"multiple_choice": outputCapProposeMultipleChoice, "multiple_select": outputCapProposeMultipleSelect,
		"true_false": outputCapProposeTrueFalse, "short_answer": outputCapProposeShortAnswer, "open_ended": outputCapProposeOpenEnded,
	}
	for _, qt := range llm.ProposeQuestionTypes() {
		for _, temp := range []*float64{nil, &retry} {
			name := "propose_" + qt
			if temp != nil {
				name += "_retry"
			}
			cases = append(cases, struct {
				name    string
				wantCap *int
				run     func() error
			}{name, intPtr(proposeCaps[qt]), func() error {
				_, err := p.ProposeQuestions(ctx, llm.ProposeQuestionsInput{QuestionType: qt, Temperature: temp})
				return err
			}})
		}
	}
	// The verifier (HU-WORKER.5, D2), plain and retry, sends 256 like the other verdicts.
	for _, temp := range []*float64{nil, &retry} {
		name := "verify_candidate"
		if temp != nil {
			name += "_retry"
		}
		cases = append(cases, struct {
			name    string
			wantCap *int
			run     func() error
		}{name, intPtr(outputCapVerify), func() error {
			// The universal output has no verdict of the verifier: this test reads only the
			// request, so a quality error of the decode is not its business.
			if _, err := p.VerifyCandidate(ctx, llm.VerifyCandidateRequest{Temperature: temp}); !errors.Is(err, llm.ErrLLMQuality) {
				return err
			}
			return nil
		}})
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
	wantKeys := []string{"model", "prompt", "stream", "format", "think", "options"}
	assertBodyShape := func(t *testing.T, name, raw, wantTemp string, wantCap int) string {
		t.Helper()
		suffixWithCap := fmt.Sprintf(`,"options":{"temperature":%s,"num_predict":%d}}`, wantTemp, wantCap)
		if !strings.HasSuffix(raw, suffixWithCap) {
			t.Fatalf("%s: el cuerpo no termina en %s: %s", name, suffixWithCap, raw)
		}
		stripped := strings.TrimSuffix(raw, fmt.Sprintf(`,"num_predict":%d}}`, wantCap)) + "}}"
		wantBareSuffix := fmt.Sprintf(`,"options":{"temperature":%s}}`, wantTemp)
		if !strings.HasSuffix(stripped, wantBareSuffix) {
			t.Fatalf("%s: al quitar num_predict no queda %s: %s", name, wantBareSuffix, stripped)
		}
		if gotKeys := topLevelJSONKeys(t, stripped); !slices.Equal(gotKeys, wantKeys) {
			t.Errorf("%s: claves de arriba = %v, se esperan %v", name, gotKeys, wantKeys)
		}
		return stripped
	}

	got := captureRequests(t, nil, 0)
	wantReview := map[string]struct {
		temp string
		cap  int
	}{
		"review_answer_short": {"0", outputCapReview},
		"review_answer_open":  {"0", outputCapReview},
		"review_answer_retry": {"0.3", outputCapReview},
		"judge_pair":          {"0", outputCapPairJudge},
		"check_criterion":     {"0", outputCapCriterion},
		"extract_ideas":       {"0", outputCapExtractIdeas},
	}

	seen := 0
	for _, req := range got {
		want, ok := wantReview[req.Name]
		if !ok {
			continue
		}
		seen++
		assertBodyShape(t, req.Name, req.Body, want.temp, want.cap)
	}
	if seen != len(wantReview) {
		t.Fatalf("se comprobaron %d peticiones de revisión, se esperaban %d", seen, len(wantReview))
	}

	// Los reintentos de par y criterio difieren de su primera llamada únicamente en options.temperature.
	rec := &bytesRecorder{}
	srv := httptest.NewServer(rec.handler(t))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, Model: "m"})
	ctx := context.Background()
	retry := llm.InvalidOutputRetryTemperature

	pairReq := llm.PairEquivalenceRequest{QuestionText: "q", Expected: "e", Candidate: "c", Language: "es"}
	rec.setName("judge_pair_base")
	if _, err := p.JudgePairEquivalence(ctx, pairReq); err != nil {
		t.Fatal(err)
	}
	pairReq.Temperature = &retry
	rec.setName("judge_pair_retry")
	if _, err := p.JudgePairEquivalence(ctx, pairReq); err != nil {
		t.Fatal(err)
	}

	critReq := llm.CriterionCheckRequest{QuestionText: "q", ExpectedAnswer: "e", Criterion: "c", StudentAnswer: "s", Language: "es"}
	rec.setName("check_criterion_base")
	if _, err := p.CheckCriterion(ctx, critReq); err != nil {
		t.Fatal(err)
	}
	critReq.Temperature = &retry
	rec.setName("check_criterion_retry")
	if _, err := p.CheckCriterion(ctx, critReq); err != nil {
		t.Fatal(err)
	}

	rec.mu.Lock()
	pairBase, pairRetry, critBase, critRetry := rec.captured[0], rec.captured[1], rec.captured[2], rec.captured[3]
	rec.mu.Unlock()

	for _, pair := range []struct {
		name string
		base capturedRequest
		ret  capturedRequest
		cap  int
	}{
		{"judge_pair", pairBase, pairRetry, outputCapPairJudge},
		{"check_criterion", critBase, critRetry, outputCapCriterion},
	} {
		assertBodyShape(t, pair.base.Name, pair.base.Body, "0", pair.cap)
		assertBodyShape(t, pair.ret.Name, pair.ret.Body, "0.3", pair.cap)
		wantRetry := strings.TrimSuffix(pair.base.Body, fmt.Sprintf(`,"options":{"temperature":0,"num_predict":%d}}`, pair.cap)) +
			fmt.Sprintf(`,"options":{"temperature":0.3,"num_predict":%d}}`, pair.cap)
		if pair.ret.Body != wantRetry {
			t.Errorf("%s: el reintento debe diferir de la primera llamada solo en options.temperature:\n got: %s\nwant: %s", pair.name, pair.ret.Body, wantRetry)
		}
	}
}

func topLevelJSONKeys(t *testing.T, raw string) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		t.Fatalf("se esperaba objeto JSON: tok=%v err=%v", tok, err)
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			t.Fatalf("leyendo clave JSON: %v", err)
		}
		key, ok := k.(string)
		if !ok {
			t.Fatalf("clave JSON inesperada: %T", k)
		}
		keys = append(keys, key)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatalf("leyendo valor de %q: %v", key, err)
		}
	}
	if _, err := dec.Token(); err != nil {
		t.Fatalf("cierre de objeto JSON: %v", err)
	}
	return keys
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

// The single «preguntar» call is gone (HU-WORKER.5, R-103): every capped kind is in the
// closed list, which no longer names it (TestCallKinds_ClosedList), so no cap is left
// behind for it.
func TestOutputCaps_SingleProposeCallIsGone(t *testing.T) {
	known := map[llm.CallKind]bool{}
	for _, k := range llm.CallKinds() {
		known[k] = true
	}
	for kind := range outputCapsByKind {
		if !known[kind] {
			t.Errorf("cap for %q, which is not in llm.CallKinds", kind)
		}
	}
}
