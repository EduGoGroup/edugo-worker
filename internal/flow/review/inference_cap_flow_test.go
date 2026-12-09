package review

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// multiLearning dispatches each attempt to its own learning double.
type multiLearning map[string]*fakeLearning

func (m multiLearning) Claim(ctx context.Context, id string) error { return m[id].Claim(ctx, id) }
func (m multiLearning) ReleaseClaim(ctx context.Context, id string) error {
	return m[id].ReleaseClaim(ctx, id)
}
func (m multiLearning) GetPendingAnswers(ctx context.Context, id string) (m2m.PendingAnswersResponse, error) {
	return m[id].GetPendingAnswers(ctx, id)
}
func (m multiLearning) PostAnswerReview(ctx context.Context, id, answerID string, r m2m.AnswerReviewRequest) (m2m.AnswerReviewResponse, error) {
	return m[id].PostAnswerReview(ctx, id, answerID, r)
}
func (m multiLearning) MarkAnswerReason(ctx context.Context, id, answerID, reason string) error {
	return m[id].MarkAnswerReason(ctx, id, answerID, reason)
}
func (m multiLearning) FinalizeAttempt(ctx context.Context, id string) (m2m.FinalizeResponse, error) {
	return m[id].FinalizeAttempt(ctx, id)
}

// The flow test of HU-IA.10: the real Ollama provider against a fake server, cap of 1,
// two reviews (the review flow, learning double) and loose material-style calls at once.
// Never two requests in flight, none expires, and the calls of one review arrive together.
func TestFlow_ReviewsAndMaterialCallsShareOneTurn(t *testing.T) {
	const (
		answersPerReview = 3
		looseCalls       = 4
	)
	markers := []string{"REV-A", "REV-B", "LOOSE"}

	var open, peak atomic.Int32
	var mu sync.Mutex
	var order []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := open.Add(1)
		defer open.Add(-1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		var req struct {
			Prompt string `json:"prompt"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		tag := "?"
		for _, m := range markers {
			if strings.Contains(req.Prompt, m) {
				tag = m
				break
			}
		}
		mu.Lock()
		order = append(order, tag)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"response": `{"verdict":"correct","score":1,"feedback":"ok"}`, "done": true})
	}))
	defer srv.Close()

	limiter, changes := watchedLimiter()
	provider := ollama.New(ollama.Config{BaseURL: srv.URL, Model: "m", Timeout: 2 * time.Second, Limiter: limiter})

	answersOf := func(marker string) *fakeLearning {
		l := newFakeLearning()
		for i := 1; i <= answersPerReview; i++ {
			a := openAnswer(fmt.Sprintf("%s-%d", marker, i))
			a.StudentAnswer = fmt.Sprintf("%s respuesta %d", marker, i)
			l.answers = append(l.answers, a)
		}
		return l
	}
	learning := multiLearning{"attempt-a": answersOf("REV-A"), "attempt-b": answersOf("REV-B")}
	clock := newFakeClock()
	lock, _ := policy.Default().Lock(string(Kind))
	p, err := New(Config{
		Engine:   newTestEngine(t, clock),
		Settings: fakeSettings{settings: settingsWith(schoolsettings.KeyReviewMode, schoolsettings.ReviewModeLocal, schoolsettings.KeyReviewFlow, schoolsettings.ReviewFlowDirect)},
		Learning: learning,
		Executors: map[string]Executor{schoolsettings.ReviewModeLocal: {
			Mode: schoolsettings.ReviewModeLocal, Provider: provider, Cause: ollama.NewTranslator(nil, nil), Turns: limiter}},
		Lock: lock, Clock: clock.Now, Logger: newRecLog(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// The test holds the only turn until every flow is waiting: all of them compete.
	busy, err := limiter.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for _, attemptID := range []string{"attempt-a", "attempt-b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Process(context.Background(), reviewEvent(t, attemptID)); err != nil {
				t.Errorf("revisión %s: %v", attemptID, err)
			}
		}()
	}
	for i := 0; i < looseCalls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A per-call turn, like the material and the preparation: no Hold.
			if _, err := provider.PrepareQuestion(context.Background(), llm.PrepRequest{QuestionText: "LOOSE pregunta"}); err != nil {
				t.Errorf("llamada suelta: %v", err)
			}
		}()
	}
	waitTurnQueue(t, changes, 2+looseCalls)
	busy()
	wg.Wait()

	if peak.Load() != 1 {
		t.Fatalf("hubo %d peticiones en vuelo con tope de 1", peak.Load())
	}
	if want := 2*answersPerReview + looseCalls; len(order) != want {
		t.Fatalf("llegaron %d peticiones, se esperaban %d: %v", len(order), want, order)
	}
	if learning["attempt-a"].finalizes+learning["attempt-b"].finalizes != 2 {
		t.Fatal("no finalizaron las dos revisiones")
	}
	// The calls of one review arrive together: its tag forms a single run.
	for _, marker := range []string{"REV-A", "REV-B"} {
		first, last, count := -1, -1, 0
		for i, tag := range order {
			if tag == marker {
				if first < 0 {
					first = i
				}
				last = i
				count++
			}
		}
		if count != answersPerReview || last-first+1 != count {
			t.Fatalf("las llamadas de %s no llegaron seguidas: %v", marker, order)
		}
	}
}
