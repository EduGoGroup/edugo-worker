package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/bootstrap"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/review"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/api"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

// The bank mode (AR-INF.1, decisions 3 and 4): runs learning's labeled bank through the
// worker's real grading lane (review.ReviewAnswerLane), one run per case, and outputs a
// table per category. It measures, it does not judge (ADR 0048): there is no PASS/FAIL
// per case, nothing is repeated and it does not exit with a code != 0 because of what
// the model says; it does if it could not run (no model, no bank, a report from another
// bank).
//
// Only the cases that learning's deterministic part left pending go through the model
// (the -deterministic report): those are the ones that reach it in production.

// bankCase es un caso del banco (internal/core/domain/testdata/answer_bank.json de
// edugo-api-learning). answer_spec viaja al carril tal cual, como lo serviría el GET
// de pendientes de learning (HU-INF.5).
type bankCase struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	Category string          `json:"category"`
	Group    string          `json:"group"`
	Question string          `json:"question"`
	Expected string          `json:"expected"`
	Student  string          `json:"student"`
	Label    string          `json:"label"`
	Rubric   string          `json:"rubric,omitempty"`
	LLMPrep  json.RawMessage `json:"llm_prep,omitempty"`
	// AnswerSpec son las alternativas y reglas de la docente (ADR 0049).
	AnswerSpec json.RawMessage `json:"answer_spec,omitempty"`
}

// deterministicReport es el informe que escribe la prueba de learning con
// ANSWER_BANK_REPORT.
type deterministicReport struct {
	BankSHA256 string `json:"bank_sha256"`
	Cases      []struct {
		ID      string `json:"id"`
		Outcome string `json:"outcome"`
	} `json:"cases"`
}

const deterministicToModel = "to_model"

// Desenlace de un caso por el carril del modelo.
const (
	bankHit           = "hit"            // el veredicto coincide con la etiqueta
	bankFalseHit      = "false_hit"      // el veredicto es más favorable que la etiqueta
	bankFalseMiss     = "false_miss"     // el veredicto es menos favorable que la etiqueta
	bankInvalid       = "invalid"        // veredicto inválido o salida que no parsea
	bankProviderError = "provider_error" // red, timeout, servidor: no es del modelo
)

// verdictRank ordena los veredictos (y las etiquetas) de menos a más favorable.
var verdictRank = map[string]int{"incorrect": 0, "partial": 1, "correct": 2}

// bankCaseRun es lo medido de un caso.
type bankCaseRun struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Category    string  `json:"category"`
	Group       string  `json:"group"`
	Label       string  `json:"label"`
	Verdict     string  `json:"verdict,omitempty"`
	Score       float64 `json:"score"`
	Points      float64 `json:"points"`
	Outcome     string  `json:"outcome"`
	Error       string  `json:"error,omitempty"`
	ElapsedMS   int64   `json:"elapsed_ms"`
	SubCalls    int     `json:"sub_calls"`
	SubInvalid  int     `json:"sub_invalid"`
	IdeasFailed bool    `json:"ideas_failed,omitempty"`
	// Columnas de la HU-INF.5.
	Calls        int      `json:"calls"`                   // llamadas al proveedor, de cualquier tipo
	EmptyByRule  bool     `json:"empty_by_rule,omitempty"` // en blanco, resuelta por regla (BlankByRule)
	NoCalls      bool     `json:"no_calls,omitempty"`      // resuelta sin ninguna llamada al modelo
	Retries      int      `json:"retries"`                 // reintentos por salida inválida (llamadas con temperatura propia)
	IdeasError   bool     `json:"ideas_error,omitempty"`   // la extracción de ideas dio error
	IdeasEmpty   bool     `json:"ideas_empty,omitempty"`   // la extracción de ideas dio una lista vacía
	ModelScore   *float64 `json:"model_score,omitempty"`   // el score del juicio global del modelo, si lo hubo
	ScoreDiffers bool     `json:"score_differs,omitempty"` // el score del modelo, escalado, no es los puntos de Go
	// ModelCalls es una entrada por petición a Ollama del caso (AR-MINT.2).
	ModelCalls            []modelCallRun `json:"model_calls"`
	CriterionVerdictFirst int            `json:"criterion_verdict_first,omitempty"`
	PairVerdictFirst      int            `json:"pair_verdict_first,omitempty"`
	CriterionVerdicts     []string       `json:"criterion_verdicts,omitempty"`
}

// bankRunData es lo que se guarda en el historial.
type bankRunData struct {
	BankFile            string        `json:"bank_file"`
	BankSHA256          string        `json:"bank_sha256"`
	DeterministicSHA256 string        `json:"deterministic_sha256"`
	BankCases           int           `json:"bank_cases"`
	ToModel             int           `json:"to_model"`
	Cases               []bankCaseRun `json:"cases"`
	Table               []bankRunRow  `json:"table"`
	Markdown            string        `json:"markdown"`
	// CallSummary y CallMarkdown: la tabla por tipo de llamada (AR-MINT.2).
	CallSummary  []callSummaryRow `json:"call_summary"`
	CallMarkdown string           `json:"call_markdown"`
}

func runBank(p llm.LLMProvider, pol policy.Policy, info runInfo, bankPath, detPath, runsDir string, calls *callRecorder) {
	if strings.TrimSpace(bankPath) == "" || strings.TrimSpace(detPath) == "" {
		fatalf("el modo bank pide -bank (el banco de learning) y -deterministic (su informe)")
	}
	// The case runs as the review flow's child: its steps take attempts, timeouts and the
	// retry temperature from flows.review of the policy (HU-WORKER.2).
	eng, err := flow.New(pol, bootstrap.FlowSpecs())
	if err != nil {
		fatalf("motor de flujos: %v", err)
	}
	bankRaw, err := os.ReadFile(bankPath)
	if err != nil {
		fatalf("leyendo el banco %q: %v", bankPath, err)
	}
	var bank struct {
		Cases []bankCase `json:"cases"`
	}
	if err := json.Unmarshal(bankRaw, &bank); err != nil || len(bank.Cases) == 0 {
		fatalf("el banco %q no parsea o está vacío: %v", bankPath, err)
	}
	detRaw, err := os.ReadFile(detPath)
	if err != nil {
		fatalf("leyendo el informe determinista %q: %v", detPath, err)
	}
	var det deterministicReport
	if err := json.Unmarshal(detRaw, &det); err != nil {
		fatalf("el informe determinista %q no parsea: %v", detPath, err)
	}
	bankSum := fileSHA256(bankRaw)
	if det.BankSHA256 != bankSum {
		fatalf("el informe determinista es de otro banco (sha256 %s, el banco es %s)", det.BankSHA256, bankSum)
	}
	outcome := make(map[string]string, len(det.Cases))
	for _, c := range det.Cases {
		outcome[c.ID] = c.Outcome
	}
	toModel := make([]bankCase, 0, len(bank.Cases))
	for _, c := range bank.Cases {
		o, ok := outcome[c.ID]
		if !ok {
			fatalf("el caso %s no está en el informe determinista", c.ID)
		}
		// Pasan las que learning dejó pendientes y todas las largas, que en
		// producción llegan siempre al modelo (decisión 4).
		if o == deterministicToModel || c.Kind == "long" {
			toModel = append(toModel, c)
		}
	}

	fmt.Printf("== llm-harness (bank) ==\n")
	fmt.Printf("provider : %s · modelo %s %s · temperatura %.0f\n", p.Name(), info.Model, info.ModelDigest, info.Temperature)
	fmt.Printf("banco    : sha256 %s · %d casos · %d llegan al modelo\n", bankSum, len(bank.Cases), len(toModel))
	fmt.Printf("worker   : %s (árbol sucio: %v)\n\n", info.WorkerCommit, info.WorkerDirty)

	log := harnessLog()
	runs := make([]bankCaseRun, 0, len(toModel))
	for i, c := range toModel {
		r := runBankCase(eng, p, c, log, calls)
		runs = append(runs, r)
		fmt.Printf("[%3d/%3d] %-26s %-15s etiqueta=%-9s veredicto=%-9s %-14s %6dms\n",
			i+1, len(toModel), c.ID, c.Category, c.Label, orDash(r.Verdict), r.Outcome, r.ElapsedMS)
	}

	table := bankTable(runs)
	md := bankRunMarkdown(info, bankSum, len(bank.Cases), table)
	fmt.Printf("\n%s", md)
	summary, callMD := summarizeBankCalls(runs)
	fmt.Printf("\n%s", callMD)
	info.OllamaPS = calls.ollamaPS()

	saveRun(runsDir, info, bankRunData{
		BankFile:            "edugo-api-learning/internal/core/domain/testdata/answer_bank.json",
		BankSHA256:          bankSum,
		DeterministicSHA256: fileSHA256(detRaw),
		BankCases:           len(bank.Cases),
		ToModel:             len(toModel),
		Cases:               runs,
		Table:               table,
		Markdown:            md,
		CallSummary:         summary,
		CallMarkdown:        callMD,
	})
}

// summarizeBankCalls es la tabla por tipo de llamada de todos los casos del banco.
func summarizeBankCalls(runs []bankCaseRun) ([]callSummaryRow, string) {
	perCase := make([][]modelCallRun, 0, len(runs))
	for _, r := range runs {
		perCase = append(perCase, r.ModelCalls)
	}
	return summarizeCalls(perCase...)
}

// harnessLog is the review lanes' logger in the harness: warnings and up, to stderr.
func harnessLog() logger.Logger {
	return logger.NewSlogAdapter(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
}

// laneExecutor is the review executor over prov (base, possibly wrapped to count calls):
// the mode and the error translator follow base, Ollama's or the paid API's, as in the
// worker. The harness has no host probe: a timeout stays time.
func laneExecutor(base, prov llm.LLMProvider) review.Executor {
	if _, ok := base.(*ollama.Provider); ok {
		return review.Executor{Mode: "local", Provider: prov, Cause: ollama.NewTranslator(nil, nil)}
	}
	return review.Executor{Mode: "api", Provider: prov, Cause: api.NewTranslator()}
}

// runBankCase runs ONE case through the real lane, a single time: as the review flow's
// child, with the attempts and timeouts of each step of the policy (no cap of its own per
// case: each row sets it).
func runBankCase(eng *flow.Engine, base llm.LLMProvider, c bankCase, log logger.Logger, calls *callRecorder) bankCaseRun {
	questionType := llm.QuestionTypeShortAnswer
	if c.Kind == "long" {
		questionType = llm.QuestionTypeOpenEnded
	}
	ans := m2m.PendingAnswer{
		AnswerID:       c.ID,
		QuestionType:   questionType,
		QuestionText:   c.Question,
		Rubric:         c.Rubric,
		ExpectedAnswer: c.Expected,
		StudentAnswer:  c.Student,
		Points:         1,
		LLMPrep:        c.LLMPrep,
		AnswerSpec:     c.AnswerSpec,
	}
	audit := &auditProvider{LLMProvider: base}
	start := time.Now()
	res, err := review.ReviewAnswerLane(context.Background(), eng,
		laneExecutor(base, audit), ans, log)
	elapsed := time.Since(start)

	r := bankCaseRun{
		ID: c.ID, Kind: c.Kind, Category: c.Category, Group: c.Group, Label: c.Label,
		Verdict: string(res.Result.Verdict), Score: res.Result.Score, Points: res.Points,
		ElapsedMS: elapsed.Milliseconds(), SubCalls: audit.subCalls, SubInvalid: audit.subInvalid,
		IdeasFailed: audit.ideasError || audit.ideasEmpty,
		Calls:       audit.calls, IdeasError: audit.ideasError, IdeasEmpty: audit.ideasEmpty,
		ModelScore: audit.modelScore, Retries: audit.retries,
		EmptyByRule:           res.BlankByRule,
		ModelCalls:            calls.take(),
		CriterionVerdictFirst: audit.criterionVerdictFirst,
		PairVerdictFirst:      audit.pairVerdictFirst,
		CriterionVerdicts:     audit.criterionVerdicts,
	}
	if err == nil && audit.calls == 0 {
		r.NoCalls = true
	}
	if err == nil && audit.modelScore != nil && math.Round(*audit.modelScore*ans.Points*100)/100 != res.Points {
		r.ScoreDiffers = true
	}
	if err != nil {
		r.Error = err.Error()
		r.Outcome = classifyLaneError(err)
		return r
	}
	switch got, want := verdictRank[r.Verdict], verdictRank[c.Label]; {
	case got == want:
		r.Outcome = bankHit
	case got > want:
		r.Outcome = bankFalseHit
	default:
		r.Outcome = bankFalseMiss
	}
	return r
}

// classifyLaneError separates what belongs to the model (an invalid verdict, an output
// that does not parse: the answer stopped on quality) from what does not (network,
// timeout, server). The flow's stop states its cause; an error without a stop is
// recognized by llm.ErrLLMQuality or by its text, «no parseable».
func classifyLaneError(err error) string {
	var stop *review.StopError
	if errors.As(err, &stop) && stop.End.Cause == flow.CauseQuality {
		return bankInvalid
	}
	if errors.Is(err, llm.ErrLLMQuality) || strings.Contains(err.Error(), "no parseable") {
		return bankInvalid
	}
	return bankProviderError
}

// auditProvider cuenta las llamadas al proveedor: las sub-llamadas de los carriles
// de lista (pares) y de criterios, la extracción de ideas y el juicio global. Un
// sub-veredicto fuera de correct|incorrect se cuenta aparte, y del juicio global se
// guarda el score que dio el modelo, para compararlo con los puntos que salieron.
type auditProvider struct {
	llm.LLMProvider
	calls                 int
	retries               int
	subCalls              int
	subInvalid            int
	criterionVerdictFirst int
	pairVerdictFirst      int
	criterionVerdicts     []string
	ideasError            bool
	ideasEmpty            bool
	modelScore            *float64
}

func (a *auditProvider) ReviewAnswer(ctx context.Context, req llm.ReviewRequest) (llm.ReviewResult, error) {
	a.calls++
	if req.Temperature != nil {
		a.retries++
	}
	res, err := a.LLMProvider.ReviewAnswer(ctx, req)
	if err == nil {
		score := res.Score
		a.modelScore = &score
	}
	return res, err
}

func (a *auditProvider) JudgePairEquivalence(ctx context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	if req.Temperature != nil {
		a.retries++
	}
	res, err := a.LLMProvider.JudgePairEquivalence(ctx, req)
	a.countSub(res, err)
	if err == nil && rawStartsWithVerdict(res.Raw) {
		a.pairVerdictFirst++
	}
	return res, err
}

func (a *auditProvider) CheckCriterion(ctx context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	if req.Temperature != nil {
		a.retries++
	}
	res, err := a.LLMProvider.CheckCriterion(ctx, req)
	a.countSub(res, err)
	if err == nil {
		a.criterionVerdicts = append(a.criterionVerdicts, string(res.Verdict))
		if rawStartsWithVerdict(res.Raw) {
			a.criterionVerdictFirst++
		}
	}
	return res, err
}

func (a *auditProvider) ExtractIdeas(ctx context.Context, req llm.ExtractIdeasRequest) ([]string, error) {
	a.calls++
	ideas, err := a.LLMProvider.ExtractIdeas(ctx, req)
	switch {
	case err != nil:
		a.ideasError = true
	case len(ideas) == 0:
		a.ideasEmpty = true
	}
	return ideas, err
}

func (a *auditProvider) countSub(res llm.ReviewResult, err error) {
	a.calls++
	a.subCalls++
	if err == nil && res.Verdict != llm.VerdictCorrect && res.Verdict != llm.VerdictIncorrect {
		a.subInvalid++
	}
}

// rawStartsWithVerdict indica si la primera clave del objeto JSON crudo del modelo es
// "verdict" (decisión 10 de HU-MINT.2: mide si el esquema llevó al modelo a emitir el
// veredicto antes que el comentario).
func rawStartsWithVerdict(raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	key, err := dec.Token()
	if err != nil {
		return false
	}
	s, ok := key.(string)
	return ok && s == "verdict"
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// bankRunRow es una fila de la tabla del modelo, por categoría.
type bankRunRow struct {
	Kind                  string `json:"kind"`
	Category              string `json:"category"`
	Arrive                int    `json:"arrive"`
	Hits                  int    `json:"hits"`
	FalseHits             int    `json:"false_hits"`
	FalseMisses           int    `json:"false_misses"`
	Invalid               int    `json:"invalid"`
	ProviderError         int    `json:"provider_errors"`
	SubCalls              int    `json:"sub_calls"`
	SubInvalid            int    `json:"sub_invalid"`
	EmptyByRule           int    `json:"empty_by_rule"`
	NoCalls               int    `json:"no_calls"`
	Retries               int    `json:"retries"`
	IdeasError            int    `json:"ideas_error"`
	IdeasEmpty            int    `json:"ideas_empty"`
	ScoreDiffers          int    `json:"score_differs"`
	CriterionVerdictFirst int    `json:"criterion_verdict_first"`
	PairVerdictFirst      int    `json:"pair_verdict_first"`
}

// bankTable agrupa los casos por categoría, en el orden en que aparecen.
func bankTable(runs []bankCaseRun) []bankRunRow {
	var order []string
	rows := map[string]*bankRunRow{}
	for _, r := range runs {
		row, ok := rows[r.Category]
		if !ok {
			row = &bankRunRow{Kind: r.Kind, Category: r.Category}
			rows[r.Category] = row
			order = append(order, r.Category)
		}
		row.Arrive++
		row.SubCalls += r.SubCalls
		row.SubInvalid += r.SubInvalid
		row.EmptyByRule += b2i(r.EmptyByRule)
		row.NoCalls += b2i(r.NoCalls)
		row.Retries += r.Retries
		row.IdeasError += b2i(r.IdeasError)
		row.IdeasEmpty += b2i(r.IdeasEmpty)
		row.ScoreDiffers += b2i(r.ScoreDiffers)
		row.CriterionVerdictFirst += r.CriterionVerdictFirst
		row.PairVerdictFirst += r.PairVerdictFirst
		switch r.Outcome {
		case bankHit:
			row.Hits++
		case bankFalseHit:
			row.FalseHits++
		case bankFalseMiss:
			row.FalseMisses++
		case bankInvalid:
			row.Invalid++
		case bankProviderError:
			row.ProviderError++
		}
	}
	out := make([]bankRunRow, 0, len(order))
	for _, cat := range order {
		out = append(out, *rows[cat])
	}
	return out
}

func bankRunMarkdown(info runInfo, bankSum string, bankCases int, table []bankRunRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Modelo: %s (digest %s, Ollama %s), temperatura %.0f. Worker %s (árbol sucio: %v).\n",
		info.Model, orDash(info.ModelDigest), orDash(info.OllamaVersion), info.Temperature, info.WorkerCommit, info.WorkerDirty)
	fmt.Fprintf(&b, "Banco: sha256 %s, %d casos.\n\n", bankSum, bankCases)
	b.WriteString("| Tipo | Categoría | Llegan | Aciertos | Falsos aciertos | Falsos rechazos | Inválidas | Errores del proveedor | Sub-llamadas | Sub-veredictos inválidos | Vacías por regla | Sin llamadas | Reintentos | Ideas con error | Ideas vacías | Score del modelo ≠ puntos | Criterio verdict 1º | Par verdict 1º |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	var t bankRunRow
	for _, r := range table {
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d |\n",
			r.Kind, r.Category, r.Arrive, r.Hits, r.FalseHits, r.FalseMisses, r.Invalid, r.ProviderError, r.SubCalls, r.SubInvalid,
			r.EmptyByRule, r.NoCalls, r.Retries, r.IdeasError, r.IdeasEmpty, r.ScoreDiffers, r.CriterionVerdictFirst, r.PairVerdictFirst)
		t.Arrive += r.Arrive
		t.Hits += r.Hits
		t.FalseHits += r.FalseHits
		t.FalseMisses += r.FalseMisses
		t.Invalid += r.Invalid
		t.ProviderError += r.ProviderError
		t.SubCalls += r.SubCalls
		t.SubInvalid += r.SubInvalid
		t.EmptyByRule += r.EmptyByRule
		t.NoCalls += r.NoCalls
		t.Retries += r.Retries
		t.IdeasError += r.IdeasError
		t.IdeasEmpty += r.IdeasEmpty
		t.ScoreDiffers += r.ScoreDiffers
		t.CriterionVerdictFirst += r.CriterionVerdictFirst
		t.PairVerdictFirst += r.PairVerdictFirst
	}
	fmt.Fprintf(&b, "| **total** | | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d |\n",
		t.Arrive, t.Hits, t.FalseHits, t.FalseMisses, t.Invalid, t.ProviderError, t.SubCalls, t.SubInvalid,
		t.EmptyByRule, t.NoCalls, t.Retries, t.IdeasError, t.IdeasEmpty, t.ScoreDiffers, t.CriterionVerdictFirst, t.PairVerdictFirst)
	return b.String()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
