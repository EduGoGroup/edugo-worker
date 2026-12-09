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
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

func defaultOutputCaps(t *testing.T) map[llm.CallKind]int {
	t.Helper()
	ex, ok := policy.Default().Executor("gen_main")
	if !ok {
		t.Fatal("default policy missing executor gen_main")
	}
	return ex.OutputCaps
}

func TestGenerate_LengthCutIsQuality(t *testing.T) {
	ctx := context.Background()
	truncated := `{"verdict":"cor`
	validA1 := `{"version":1,"chunk_topic":"t","summary":"s"}`
	caps := defaultOutputCaps(t)

	cases := []struct {
		name      string
		evalCount int
		wantCap   string
		onCall    int
		run       func(p *Provider) error
	}{
		{"ReviewAnswer", 251, "256", 0, func(p *Provider) error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer})
			return err
		}},
		{"JudgePairEquivalence", 251, "256", 0, func(p *Provider) error {
			_, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{})
			return err
		}},
		{"CheckCriterion", 251, "256", 0, func(p *Provider) error {
			_, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{})
			return err
		}},
		{"ExtractIdeas", 251, "256", 0, func(p *Provider) error {
			_, err := p.ExtractIdeas(ctx, llm.ExtractIdeasRequest{})
			return err
		}},
		{"ScoreRelevance", 251, "256", 0, func(p *Provider) error {
			_, err := p.ScoreRelevance(ctx, llm.RelevanceRequest{})
			return err
		}},
		{"DigestChunk_A1", 507, "512", 0, func(p *Provider) error {
			_, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x"})
			return err
		}},
		{"DigestChunk_A2", 763, "768", 2, func(p *Provider) error {
			_, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x"})
			return err
		}},
		{"ProposeQuestions", 1019, "1024", 0, func(p *Provider) error {
			_, err := p.ProposeQuestions(ctx, llm.ProposeQuestionsInput{QuestionType: "true_false"})
			return err
		}},
		{"PrepareQuestion", 900, "", 0, func(p *Provider) error {
			_, err := p.PrepareQuestion(ctx, llm.PrepRequest{})
			return err
		}},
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

			err := tc.run(New(Config{BaseURL: srv.URL, Model: "m", OutputCaps: caps}))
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
	p := New(Config{BaseURL: srv.URL, Model: "m", OutputCaps: defaultOutputCaps(t)})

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
	caps := defaultOutputCaps(t)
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
			p := New(Config{BaseURL: srv.URL, Model: "m", OutputCaps: caps})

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
	caps := defaultOutputCaps(t)
	p := New(Config{BaseURL: srv.URL, Model: "m", OutputCaps: caps})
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
		{"review_answer", intPtr(caps[llm.CallReviewAnswer]), func() error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer})
			return err
		}},
		{"review_answer_retry", intPtr(caps[llm.CallReviewAnswer]), func() error {
			_, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer, Temperature: &retry})
			return err
		}},
		{"judge_pair", intPtr(caps[llm.CallJudgePair]), func() error {
			_, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{})
			return err
		}},
		{"judge_pair_retry", intPtr(caps[llm.CallJudgePair]), func() error {
			_, err := p.JudgePairEquivalence(ctx, llm.PairEquivalenceRequest{Temperature: &retry})
			return err
		}},
		{"check_criterion", intPtr(caps[llm.CallCheckCriterion]), func() error {
			_, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{})
			return err
		}},
		{"check_criterion_retry", intPtr(caps[llm.CallCheckCriterion]), func() error {
			_, err := p.CheckCriterion(ctx, llm.CriterionCheckRequest{Temperature: &retry})
			return err
		}},
		{"extract_ideas", intPtr(caps[llm.CallExtractIdeas]), func() error {
			_, err := p.ExtractIdeas(ctx, llm.ExtractIdeasRequest{})
			return err
		}},
		{"score_relevance", intPtr(caps[llm.CallScoreRelevance]), func() error {
			_, err := p.ScoreRelevance(ctx, llm.RelevanceRequest{})
			return err
		}},
	}
	proposeCaps := map[string]int{
		"multiple_choice": caps[llm.CallProposeMultipleChoice],
		"multiple_select": caps[llm.CallProposeMultipleSelect],
		"true_false":      caps[llm.CallProposeTrueFalse],
		"short_answer":    caps[llm.CallProposeShortAnswer],
		"open_ended":      caps[llm.CallProposeOpenEnded],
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
	for _, temp := range []*float64{nil, &retry} {
		name := "verify_candidate"
		if temp != nil {
			name += "_retry"
		}
		cases = append(cases, struct {
			name    string
			wantCap *int
			run     func() error
		}{name, intPtr(caps[llm.CallVerifyCandidate]), func() error {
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
		if optsA1["num_predict"] != float64(caps[llm.CallDigestSummary]) {
			t.Errorf("DigestChunk A1 (temp=%v): num_predict = %v, se esperaba %d", temp, optsA1["num_predict"], caps[llm.CallDigestSummary])
		}
		if optsA2["num_predict"] != float64(caps[llm.CallDigestIdeas]) {
			t.Errorf("DigestChunk A2 (temp=%v): num_predict = %v, se esperaba %d", temp, optsA2["num_predict"], caps[llm.CallDigestIdeas])
		}
	}
}

func TestGenerate_WithoutOutputCapsSendsNone(t *testing.T) {
	var bodies []map[string]any
	response := `{"category":"central",` + strings.TrimPrefix(universalModelOutput, "{")
	srv := capturingServer(t, response, &bodies)
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, Model: "m"})
	ctx := context.Background()

	if _, err := p.ReviewAnswer(ctx, llm.ReviewRequest{QuestionType: llm.QuestionTypeShortAnswer}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.DigestChunk(ctx, llm.DigestChunkInput{ChunkText: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ProposeQuestions(ctx, llm.ProposeQuestionsInput{QuestionType: "true_false"}); err != nil {
		t.Fatal(err)
	}
	for i, b := range bodies {
		opts := b["options"].(map[string]any)
		if rawCap, hasCap := opts["num_predict"]; hasCap {
			t.Errorf("petición %d sin OutputCaps no debía enviar num_predict, envió %v", i, rawCap)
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

	caps := defaultOutputCaps(t)
	got := captureRequests(t, nil, 0)
	wantReview := map[string]struct {
		temp string
		cap  int
	}{
		"review_answer_short": {"0", caps[llm.CallReviewAnswer]},
		"review_answer_open":  {"0", caps[llm.CallReviewAnswer]},
		"review_answer_retry": {"0.3", caps[llm.CallReviewAnswer]},
		"judge_pair":          {"0", caps[llm.CallJudgePair]},
		"check_criterion":     {"0", caps[llm.CallCheckCriterion]},
		"extract_ideas":       {"0", caps[llm.CallExtractIdeas]},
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

	rec := &bytesRecorder{}
	srv := httptest.NewServer(rec.handler(t))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, Model: "m", OutputCaps: caps})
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
		{"judge_pair", pairBase, pairRetry, caps[llm.CallJudgePair]},
		{"check_criterion", critBase, critRetry, caps[llm.CallCheckCriterion]},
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

// twoAttempts runs a review call like the review policy row (2 attempts, the 2nd at 0.3).
func twoAttempts(ctx context.Context, call func(context.Context, *float64) (llm.ReviewResult, error)) (llm.ReviewResult, error) {
	var temp *float64
	for try := 1; ; try++ {
		res, err := call(ctx, temp)
		if err == nil {
			res, err = llm.ValidateVerdictOutput(res, llm.BinaryVerdicts)
		}
		if err == nil || !errors.Is(err, llm.ErrLLMQuality) || try == 2 {
			return res, err
		}
		retry := llm.InvalidOutputRetryTemperature
		temp = &retry
	}
}

func TestReviewCall_LengthCutIsQuality(t *testing.T) {
	ctx := context.Background()
	caps := defaultOutputCaps(t)
	reviewCap := caps[llm.CallReviewAnswer]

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
					generateMetrics: generateMetrics{DoneReason: "length", EvalCount: reviewCap},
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

		p := New(Config{BaseURL: srv.URL, Model: "m", OutputCaps: caps})
		res, err := twoAttempts(ctx, func(ctx context.Context, temp *float64) (llm.ReviewResult, error) {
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
		if opts1["temperature"] != float64(0) || opts1["num_predict"] != float64(reviewCap) || opts1["seed"] != nil {
			t.Errorf("llamada 1 inesperada: %v", opts1)
		}
		if opts2["temperature"] != llm.InvalidOutputRetryTemperature || opts2["num_predict"] != float64(reviewCap) || opts2["seed"] != nil {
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
				generateMetrics: generateMetrics{DoneReason: "length", EvalCount: reviewCap},
			})
		}))
		defer srv.Close()

		p := New(Config{BaseURL: srv.URL, Model: "m", OutputCaps: caps})
		_, err := twoAttempts(ctx, func(ctx context.Context, temp *float64) (llm.ReviewResult, error) {
			return p.ReviewAnswer(ctx, llm.ReviewRequest{
				QuestionType: llm.QuestionTypeShortAnswer,
				Temperature:  temp,
			})
		})
		if !errors.Is(err, llm.ErrLLMQuality) {
			t.Fatalf("dos cortes debían devolver un error de calidad, salió: %v", err)
		}
		if got := n.Load(); got != 2 {
			t.Fatalf("se esperaban exactamente 2 llamadas, hubo %d", got)
		}
	})
}

func intPtr(v int) *int {
	return &v
}

func TestOutputCaps_SingleProposeCallIsGone(t *testing.T) {
	known := map[llm.CallKind]bool{}
	for _, k := range llm.CallKinds() {
		known[k] = true
	}
	for kind := range defaultOutputCaps(t) {
		if !known[kind] {
			t.Errorf("cap for %q, which is not in llm.CallKinds", kind)
		}
	}
}
