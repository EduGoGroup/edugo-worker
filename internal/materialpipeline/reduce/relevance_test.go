package reduce

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"syscall"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
)

func relevanceEng(t *testing.T) RelevanceEngine {
	t.Helper()
	tr := ollama.NewTranslator(func(context.Context) error { return nil }, nil)
	return RelevanceEngine{Engine: testReduceEngine(t), Flow: "material", LocalCause: tr, APICause: tr}
}

// --- fakes de la pasada 2 ---

// fakeRelevanceJudge puntúa según una función inyectada; cuenta llamadas para verificar
// idempotencia y reintentos.
type fakeRelevanceJudge struct {
	fn    func(req llm.RelevanceRequest) (llm.RelevanceResult, error)
	calls int
}

func (j *fakeRelevanceJudge) ScoreRelevance(_ context.Context, req llm.RelevanceRequest) (llm.RelevanceResult, error) {
	j.calls++
	return j.fn(req)
}

func constScore(s float64) func(llm.RelevanceRequest) (llm.RelevanceResult, error) {
	return func(llm.RelevanceRequest) (llm.RelevanceResult, error) {
		return llm.RelevanceResult{Score: s}, nil
	}
}

// fakeChunkResolver resuelve chunk_text desde un mapa (chunkID→texto); err fuerza fallo.
type fakeChunkResolver struct {
	texts map[string]string
	err   error
	calls int
}

func (r *fakeChunkResolver) ChunkText(_ context.Context, chunkID string) (string, error) {
	r.calls++
	if r.err != nil {
		return "", r.err
	}
	return r.texts[chunkID], nil
}

func scoreByID(s *fakeStore) map[string]*float64 {
	m := make(map[string]*float64, len(s.records))
	for _, r := range s.records {
		m[r.ID] = r.Score
	}
	return m
}

// --- tests de relevancia ---

// Central (score alto) sobrevive con score; periférica bajo umbral se descarta; no-responde
// se descarta. Una candidata por llamada.
func TestRelevance_CentralPeriphericaNoResponde(t *testing.T) {
	store := &fakeStore{records: []m2m.CandidateRecord{
		candRecord("central", 0, "short_answer", "pregunta central", "r", nil, []string{"idea uno"}),
		candRecord("periferica", 1, "short_answer", "pregunta periferica", "r", nil, []string{"idea dos"}),
		candRecord("fuera", 2, "short_answer", "pregunta fuera", "r", nil, []string{"idea tres"}),
	}}
	judge := &fakeRelevanceJudge{fn: func(req llm.RelevanceRequest) (llm.RelevanceResult, error) {
		switch req.QuestionText {
		case "pregunta central":
			return llm.RelevanceResult{Score: 0.9}, nil
		case "pregunta periferica":
			return llm.RelevanceResult{Score: 0.2}, nil // < 0.4 → descartada
		default:
			return llm.RelevanceResult{Score: 0.0}, nil
		}
	}}

	pass := NewRelevancePass(store, judge, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{})
	rep, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Processed != 3 || rep.Scored != 3 {
		t.Fatalf("Processed/Scored = %d/%d, quiero 3/3", rep.Processed, rep.Scored)
	}
	if rep.DroppedIrrelevant != 2 {
		t.Fatalf("DroppedIrrelevant = %d, quiero 2", rep.DroppedIrrelevant)
	}
	st := statusByID(store)
	if st["central"] != statusCandidate {
		t.Fatalf("la central debe seguir en candidate, está en %q", st["central"])
	}
	if st["periferica"] != statusDroppedIrrelevant || st["fuera"] != statusDroppedIrrelevant {
		t.Fatalf("periferica/fuera deben caer a dropped_irrelevant: %q/%q", st["periferica"], st["fuera"])
	}
	sc := scoreByID(store)
	if sc["central"] == nil || *sc["central"] != 0.9 {
		t.Fatalf("score de central debe ser 0.9, es %v", sc["central"])
	}
	if !rep.IdeasFromSource {
		t.Fatalf("IdeasFromSource debe reportar la desviación (main_ideas de source_ideas)")
	}
}

// Idempotencia: una candidata que YA trae score no se re-llama.
func TestRelevance_Idempotent_ScorePresente(t *testing.T) {
	rec := candRecord("a", 0, "short_answer", "q", "r", nil, []string{"idea"})
	existing := 0.8
	rec.Score = &existing
	store := &fakeStore{records: []m2m.CandidateRecord{rec}}
	judge := &fakeRelevanceJudge{fn: constScore(0.1)}

	pass := NewRelevancePass(store, judge, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{})
	rep, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if judge.calls != 0 {
		t.Fatalf("no debe re-llamar al modelo si ya hay score, llamó %d veces", judge.calls)
	}
	if rep.SkippedScored != 1 || rep.Processed != 0 {
		t.Fatalf("SkippedScored/Processed = %d/%d, quiero 1/0", rep.SkippedScored, rep.Processed)
	}
	if statusByID(store)["a"] != statusCandidate {
		t.Fatalf("la candidata ya puntuada no debe cambiar de estado")
	}
}

// Las terminales se saltan (idempotencia por status).
func TestRelevance_SkipsTerminal(t *testing.T) {
	rec := candRecord("d", 0, "short_answer", "q", "r", nil, []string{"idea"})
	rec.Status = statusDroppedDup
	store := &fakeStore{records: []m2m.CandidateRecord{rec}}
	judge := &fakeRelevanceJudge{fn: constScore(0.9)}

	pass := NewRelevancePass(store, judge, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{})
	rep, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if judge.calls != 0 || rep.Processed != 0 {
		t.Fatalf("una terminal no debe procesarse (calls=%d, processed=%d)", judge.calls, rep.Processed)
	}
}

// Fallo del LLM dos veces → score nil, NO se descarta (conservador). Reintenta una vez.
func TestRelevance_LLMFallaDosVeces_NoDescarta(t *testing.T) {
	store := &fakeStore{records: []m2m.CandidateRecord{
		candRecord("a", 0, "short_answer", "q", "r", nil, []string{"idea"}),
	}}
	judge := &fakeRelevanceJudge{fn: func(llm.RelevanceRequest) (llm.RelevanceResult, error) {
		return llm.RelevanceResult{}, errors.New("salida malformada")
	}}

	pass := NewRelevancePass(store, judge, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{})
	rep, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if judge.calls != 2 {
		t.Fatalf("debe reintentar una vez (2 llamadas), hizo %d", judge.calls)
	}
	if rep.Unscored != 1 || rep.Scored != 0 || rep.DroppedIrrelevant != 0 {
		t.Fatalf("Unscored/Scored/Dropped = %d/%d/%d, quiero 1/0/0", rep.Unscored, rep.Scored, rep.DroppedIrrelevant)
	}
	if statusByID(store)["a"] != statusCandidate {
		t.Fatalf("un fallo de infra NO debe descartar: debe seguir en candidate")
	}
	if scoreByID(store)["a"] != nil {
		t.Fatalf("score debe quedar nil ante fallo del modelo")
	}
}

// Fallo la primera, éxito la segunda: el reintento rescata el puntaje.
func TestRelevance_ReintentoRescata(t *testing.T) {
	store := &fakeStore{records: []m2m.CandidateRecord{
		candRecord("a", 0, "short_answer", "q", "r", nil, []string{"idea"}),
	}}
	attempt := 0
	judge := &fakeRelevanceJudge{fn: func(llm.RelevanceRequest) (llm.RelevanceResult, error) {
		attempt++
		if attempt == 1 {
			return llm.RelevanceResult{}, errors.New("primer intento malformado")
		}
		return llm.RelevanceResult{Score: 0.7}, nil
	}}

	pass := NewRelevancePass(store, judge, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{})
	rep, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Scored != 1 || rep.Unscored != 0 {
		t.Fatalf("el reintento debe rescatar el score (Scored=%d, Unscored=%d)", rep.Scored, rep.Unscored)
	}
	if sc := scoreByID(store)["a"]; sc == nil || *sc != 0.7 {
		t.Fatalf("score debe ser 0.7 tras el reintento, es %v", sc)
	}
}

// Modo "api": una candidata local_only (cita verbatim del chunk) usa SIEMPRE el provider
// local; una candidata sin cita usa el de API.
func TestRelevance_LocalOnly_FuerzaLocalEnModoAPI(t *testing.T) {
	verbatim := words(30) // 30 palabras que estarán íntegras en el chunk
	recVerbatim := candRecord("verb", 0, "short_answer", verbatim, "r", nil, []string{"idea"})
	recVerbatim.ChunkID = "chunk-verb"
	recNormal := candRecord("norm", 1, "short_answer", "pregunta corta y original", "r", nil, []string{"idea"})
	recNormal.ChunkID = "chunk-norm"
	store := &fakeStore{records: []m2m.CandidateRecord{recVerbatim, recNormal}}

	localJudge := &fakeRelevanceJudge{fn: constScore(0.9)}
	apiJudge := &fakeRelevanceJudge{fn: constScore(0.9)}
	resolver := &fakeChunkResolver{texts: map[string]string{
		"chunk-verb": "contexto previo " + words(30) + " contexto posterior",
		"chunk-norm": "un chunk breve sin relacion literal",
	}}

	pass := NewRelevancePass(store, localJudge, apiJudge, resolver,
		relevanceEng(t), RelevanceConfig{Mode: relevanceModeAPI}, &nopLogger{})
	rep, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// La verbatim va por local; la normal por API.
	if localJudge.calls != 1 {
		t.Fatalf("la candidata local_only debe usar el provider local (localJudge.calls=%d)", localJudge.calls)
	}
	if apiJudge.calls != 1 {
		t.Fatalf("la candidata sin cita debe usar el provider API (apiJudge.calls=%d)", apiJudge.calls)
	}
	if rep.LocalForced != 1 {
		t.Fatalf("LocalForced = %d, quiero 1 (solo la verbatim)", rep.LocalForced)
	}
}

// Modo "api" sin resolver de chunk_text: no se puede verificar la cita → conservador, todo
// va por local (nunca se arriesga una fuga por API).
func TestRelevance_ModoAPI_SinResolver_CaeALocal(t *testing.T) {
	store := &fakeStore{records: []m2m.CandidateRecord{
		candRecord("a", 0, "short_answer", "q", "r", nil, []string{"idea"}),
	}}
	localJudge := &fakeRelevanceJudge{fn: constScore(0.9)}
	apiJudge := &fakeRelevanceJudge{fn: constScore(0.9)}

	pass := NewRelevancePass(store, localJudge, apiJudge, nil,
		relevanceEng(t), RelevanceConfig{Mode: relevanceModeAPI}, &nopLogger{})
	rep, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if apiJudge.calls != 0 || localJudge.calls != 1 {
		t.Fatalf("sin resolver todo debe ir por local (local=%d, api=%d)", localJudge.calls, apiJudge.calls)
	}
	if rep.LocalForced != 1 {
		t.Fatalf("LocalForced = %d, quiero 1", rep.LocalForced)
	}
}

// --- tests del acotado de ideas del prompt (bug de escala CONASET) ---

// genIdeas produce n ideas distintas y deterministas.
func genIdeas(prefix string, n int) []string {
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = fmt.Sprintf("%s idea %d", prefix, i)
	}
	return out
}

func countNotIn(ideas, exclude []string) int {
	set := make(map[string]struct{}, len(exclude))
	for _, e := range exclude {
		set[e] = struct{}{}
	}
	c := 0
	for _, idea := range ideas {
		if _, ok := set[idea]; !ok {
			c++
		}
	}
	return c
}

// Agregado gigante (500 ideas): la muestra global respeta el tope; el total no explota.
func TestIdeasForCandidate_ToperRespetadoAgregadoGigante(t *testing.T) {
	source := []string{"origen A", "origen B"}
	aggregate := genIdeas("agg", 500)
	const maxGlobal = 50

	ideas := ideasForCandidate(source, aggregate, maxGlobal)

	// Las del origen no viven en el agregado → la porción global es todo lo que no es origen.
	global := countNotIn(ideas, source)
	if global > maxGlobal {
		t.Fatalf("porción global = %d, no debe superar el tope %d", global, maxGlobal)
	}
	if global != maxGlobal {
		t.Fatalf("con agregado gigante la muestra debe llenar el tope: global=%d, quiero %d", global, maxGlobal)
	}
	if len(ideas) != len(source)+maxGlobal {
		t.Fatalf("total = %d, quiero %d (origen %d + tope %d)", len(ideas), len(source)+maxGlobal, len(source), maxGlobal)
	}
}

// Las source_ideas del origen SIEMPRE están, aunque no aparezcan en el agregado; y no se
// duplican si el agregado también las trae.
func TestIdeasForCandidate_SourceSiemprePresentes(t *testing.T) {
	source := []string{"origen X", "origen Y", "origen Z"}
	// El agregado incluye una del origen (para probar el dedup) más ruido.
	aggregate := append([]string{"origen Y"}, genIdeas("agg", 10)...)

	ideas := ideasForCandidate(source, aggregate, 50)

	for _, s := range source {
		found := false
		for _, idea := range ideas {
			if idea == s {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("la idea de origen %q debe estar siempre presente", s)
		}
	}
	// "origen Y" aparece una sola vez (dedup exacto contra el origen).
	n := 0
	for _, idea := range ideas {
		if idea == "origen Y" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("origen Y debe aparecer una sola vez (dedup), apareció %d", n)
	}
}

// Determinismo: misma entrada → exactamente la misma salida (sin aleatoriedad).
func TestIdeasForCandidate_Determinista(t *testing.T) {
	source := []string{"origen A"}
	aggregate := genIdeas("agg", 500)

	a := ideasForCandidate(source, aggregate, 50)
	b := ideasForCandidate(source, aggregate, 50)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("ideasForCandidate no es determinista:\n a=%v\n b=%v", a, b)
	}
}

// Agregado más chico que el tope: pasa entero (nada se recorta).
func TestIdeasForCandidate_AgregadoChicoPasaEntero(t *testing.T) {
	source := []string{"origen A"}
	aggregate := genIdeas("agg", 12) // < tope

	ideas := ideasForCandidate(source, aggregate, 50)

	for _, agg := range aggregate {
		found := false
		for _, idea := range ideas {
			if idea == agg {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("con agregado chico todas deben pasar; falta %q", agg)
		}
	}
	if len(ideas) != len(source)+len(aggregate) {
		t.Fatalf("total = %d, quiero %d (origen + agregado entero)", len(ideas), len(source)+len(aggregate))
	}
}

// A service failure on candidate k persists the k-1 prior scores via UpdateCandidates,
// returns *StepStopError{Effect: flow.ParkFlow}, stops calling ScoreRelevance, and
// skips already-scored candidates on resume.
func TestRelevance_ServiceFailurePersistsPreviousAndResumes(t *testing.T) {
	store := &fakeStore{records: []m2m.CandidateRecord{
		candRecord("c1", 0, "short_answer", "p1", "r", nil, []string{"idea 1"}),
		candRecord("c2", 1, "short_answer", "p2", "r", nil, []string{"idea 2"}),
		candRecord("c3", 2, "short_answer", "p3", "r", nil, []string{"idea 3"}),
		candRecord("c4", 3, "short_answer", "p4", "r", nil, []string{"idea 4"}),
	}}
	failOnThird := true
	var calls []string
	judge := &fakeRelevanceJudge{fn: func(req llm.RelevanceRequest) (llm.RelevanceResult, error) {
		calls = append(calls, req.QuestionText)
		if failOnThird && req.QuestionText == "p3" {
			return llm.RelevanceResult{}, fmt.Errorf("ollama request failed: %w", syscall.ECONNREFUSED)
		}
		return llm.RelevanceResult{Score: 0.85}, nil
	}}

	pass := NewRelevancePass(store, judge, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{})
	_, err := pass.Run(context.Background(), "job-1")
	var stopErr *StepStopError
	if !errors.As(err, &stopErr) {
		t.Fatalf("se esperaba *StepStopError ante caída de servicio, got: %v", err)
	}
	if stopErr.Effect != flow.ParkFlow || stopErr.Step != "score_relevance" || stopErr.Cause != flow.CauseService || stopErr.Reason != "score_relevance_service" {
		t.Fatalf("StepStopError inesperado: %+v", stopErr)
	}
	if len(calls) != 3 || calls[0] != "p1" || calls[1] != "p2" || calls[2] != "p3" {
		t.Fatalf("no debe llamar a ScoreRelevance después de k=3: calls=%v", calls)
	}
	sc := scoreByID(store)
	if sc["c1"] == nil || *sc["c1"] != 0.85 || sc["c2"] == nil || *sc["c2"] != 0.85 {
		t.Fatalf("los k-1 scores previos debían persistirse en UpdateCandidates antes de aparcar: %v", sc)
	}
	if sc["c3"] != nil || sc["c4"] != nil {
		t.Fatalf("c3 y c4 no debían tener score: %v", sc)
	}

	// Resume: the service recovers; only c3 and c4 are scored (0 calls for c1 and c2).
	failOnThird = false
	calls = nil
	rep2, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("reanudación falló: %v", err)
	}
	if len(calls) != 2 || calls[0] != "p3" || calls[1] != "p4" {
		t.Fatalf("al reanudar debe saltar c1 y c2 ya puntuadas: calls=%v", calls)
	}
	if rep2.SkippedScored != 2 || rep2.Scored != 2 {
		t.Fatalf("reporte inesperado al reanudar: %+v", rep2)
	}
}

// Dropped statuses (dropped_irrelevant, dropped_dup) must not leak source_ideas into
// aggregateSourceIdeas or the relevance prompt; candidate and selected are included.
func TestAggregateSourceIdeas_ExcludesDropped(t *testing.T) {
	cand := candRecord("c1", 0, "short_answer", "q live", "r", nil, []string{"idea live"})
	sel := candRecord("s1", 1, "short_answer", "q sel", "r", nil, []string{"idea selected"})
	sel.Status = statusSelected
	dropIrr := candRecord("d1", 2, "short_answer", "q irr", "r", nil, []string{"idea dropped irr"})
	dropIrr.Status = statusDroppedIrrelevant
	dropDup := candRecord("d2", 3, "short_answer", "q dup", "r", nil, []string{"idea dropped dup"})
	dropDup.Status = statusDroppedDup

	records := []m2m.CandidateRecord{cand, sel, dropIrr, dropDup}
	want := []string{"idea live", "idea selected"}
	if got := aggregateSourceIdeas(records); !reflect.DeepEqual(got, want) {
		t.Fatalf("aggregateSourceIdeas = %v, want %v", got, want)
	}

	var seenIdeas []string
	judge := &fakeRelevanceJudge{fn: func(req llm.RelevanceRequest) (llm.RelevanceResult, error) {
		seenIdeas = req.MainIdeas
		return llm.RelevanceResult{Score: 0.9}, nil
	}}
	store := &fakeStore{records: records}
	if _, err := NewRelevancePass(store, judge, nil, nil, relevanceEng(t), RelevanceConfig{}, &nopLogger{}).Run(context.Background(), "job-1"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !reflect.DeepEqual(seenIdeas, want) {
		t.Fatalf("prompt MainIdeas = %v, want %v", seenIdeas, want)
	}
}

type fixedCause flow.Cause

func (c fixedCause) Cause(context.Context, error) flow.Cause { return flow.Cause(c) }

// In API mode with APICause == nil, an API error must not fall back to LocalCause
// (which would park the flow as CauseService); instead flow.FromError classifies it
// as CauseUnknown, retries once (2 attempts), and leaves the candidate unscored.
func TestRelevance_APIMode_NilAPICauseDoesNotFallbackToLocalCause(t *testing.T) {
	rec := candRecord("a", 0, "short_answer", "pregunta original corta", "r", nil, []string{"idea"})
	rec.ChunkID = "chunk-a"
	store := &fakeStore{records: []m2m.CandidateRecord{rec}}

	localJudge := &fakeRelevanceJudge{fn: constScore(0.9)}
	apiJudge := &fakeRelevanceJudge{fn: func(llm.RelevanceRequest) (llm.RelevanceResult, error) {
		return llm.RelevanceResult{}, errors.New("api 502 bad gateway")
	}}
	resolver := &fakeChunkResolver{texts: map[string]string{"chunk-a": "chunk sin coincidencia literal"}}
	eng := RelevanceEngine{
		Engine:     testReduceEngine(t),
		Flow:       "material",
		LocalCause: fixedCause(flow.CauseService),
		APICause:   nil,
	}

	pass := NewRelevancePass(store, localJudge, apiJudge, resolver, eng, RelevanceConfig{Mode: relevanceModeAPI}, &nopLogger{})
	rep, err := pass.Run(context.Background(), "job-1")
	if err != nil {
		t.Fatalf("expected no StepStopError when APICause is nil, got: %v", err)
	}
	if apiJudge.calls != 2 || localJudge.calls != 0 {
		t.Fatalf("expected 2 API attempts and 0 local calls, got api=%d local=%d", apiJudge.calls, localJudge.calls)
	}
	if rep.Unscored != 1 || rep.Scored != 0 || scoreByID(store)["a"] != nil || statusByID(store)["a"] != statusCandidate {
		t.Fatalf("expected unscored candidate preserved, rep=%+v score=%v status=%q", rep, scoreByID(store)["a"], statusByID(store)["a"])
	}
}

type ctxCheckStore struct {
	*fakeStore
	updateCtxErr error
	hasDeadline  bool
}

func (s *ctxCheckStore) UpdateCandidates(ctx context.Context, updates []m2m.CandidateUpdate) (int, error) {
	s.updateCtxErr = ctx.Err()
	_, s.hasDeadline = ctx.Deadline()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return s.fakeStore.UpdateCandidates(ctx, updates)
}

// Canceling ctx right after the last ScoreRelevance completes must not drop the final
// UpdateCandidates call: final persistence uses context.WithoutCancel with a bounded timeout.
func TestRelevance_FinalSaveSurvivesContextCancel(t *testing.T) {
	base := &fakeStore{records: []m2m.CandidateRecord{
		candRecord("c1", 0, "short_answer", "p1", "r", nil, []string{"idea 1"}),
		candRecord("c2", 1, "short_answer", "p2", "r", nil, []string{"idea 2"}),
	}}
	store := &ctxCheckStore{fakeStore: base}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	completed := 0
	tr := ollama.NewTranslator(func(context.Context) error { return nil }, nil)
	eng := RelevanceEngine{
		Engine: testReduceEngine(t, flow.WithObserver(func(flow.TryEvent) {
			completed++
			if completed == 2 {
				cancel()
			}
		})),
		Flow:       "material",
		LocalCause: tr,
		APICause:   tr,
	}
	judge := &fakeRelevanceJudge{fn: constScore(0.85)}

	rep, err := NewRelevancePass(store, judge, nil, nil, eng, RelevanceConfig{}, &nopLogger{}).Run(ctx, "job-1")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("expected parent ctx to be canceled before final save")
	}
	if store.updateCtxErr != nil || !store.hasDeadline {
		t.Fatalf("expected non-canceled context with deadline, got err=%v hasDeadline=%v", store.updateCtxErr, store.hasDeadline)
	}
	sc := scoreByID(base)
	if rep.Scored != 2 || sc["c1"] == nil || *sc["c1"] != 0.85 || sc["c2"] == nil || *sc["c2"] != 0.85 {
		t.Fatalf("expected both scores persisted, rep=%+v scores=%v", rep, sc)
	}
}
