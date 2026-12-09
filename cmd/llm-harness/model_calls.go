package main

// model_calls.go — la telemetría por llamada a Ollama en el historial (AR-MINT.2).
// Un registrador con candado recibe un llm.ModelCall por petición abierta (del
// proveedor y del embedder, vía OnCall) y entrega las de cada caso al cerrarlo: los
// casos van uno tras otro y dentro de un caso no hay llamadas en paralelo, así que el
// orden basta para saber de quién es cada una. Solo en los modos bank y material.
// Al final, una tabla por tipo de llamada y, en la cabecera, lo que /api/ps dice del
// modelo cargado. Mide, no juzga (ADR 0048): la tabla se lee, sin umbral.

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// modelCallRun es una llamada tal como queda en el historial: los campos de la línea
// de log del worker (los nombres de Ollama, las duraciones en ms) más la temperatura,
// la clase de fallo y, solo cuando cuenta algo, el texto que devolvió el modelo.
type modelCallRun struct {
	Kind                  string  `json:"kind"`
	Model                 string  `json:"model"`
	Temperature           float64 `json:"temperature"`
	Status                int     `json:"status"`
	ErrorKind             string  `json:"error_kind,omitempty"`
	PromptEvalCount       int     `json:"prompt_eval_count"`
	PromptEvalCachedCount *int    `json:"prompt_eval_cached_count,omitempty"`
	EvalCount             int     `json:"eval_count"`
	LoadDurationMS        int64   `json:"load_duration_ms"`
	PromptEvalDurationMS  int64   `json:"prompt_eval_duration_ms"`
	EvalDurationMS        int64   `json:"eval_duration_ms"`
	TotalDurationMS       int64   `json:"total_duration_ms"`
	WallMS                int64   `json:"wall_ms"`
	DoneReason            string  `json:"done_reason,omitempty"`
	Output                string  `json:"output,omitempty"`
}

// callRecorder junta las llamadas del caso en curso. Un recorder nil no registra nada
// (los modos que no son bank ni material).
type callRecorder struct {
	mu    sync.Mutex
	calls []llm.ModelCall
	// psURLs son las bases de Ollama para /api/ps; vacías con el proveedor de pago.
	psURLs []string
}

func newCallRecorder(psURLs ...string) *callRecorder {
	var clean []string
	seen := make(map[string]struct{}, len(psURLs))
	for _, raw := range psURLs {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		clean = append(clean, u)
	}
	return &callRecorder{psURLs: clean}
}

// observer es el OnCall que se le da al cliente: nil si no hay recorder (un método de
// un puntero nil sería una función no nil).
func (r *callRecorder) observer() llm.ModelCallObserver {
	if r == nil {
		return nil
	}
	return r.observe
}

func (r *callRecorder) observe(c llm.ModelCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, c)
}

// take entrega las llamadas del caso que cierra y vacía el recorder: lo de un caso no
// pasa al siguiente. El texto se guarda solo en los tres casos de la decisión 5.
func (r *callRecorder) take() []modelCallRun {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	calls := r.calls
	r.calls = nil
	r.mu.Unlock()

	out := make([]modelCallRun, 0, len(calls))
	for i, c := range calls {
		run := modelCallRun{
			Kind: string(c.Kind), Model: c.Model, Temperature: c.Temperature, Status: c.Status,
			ErrorKind: c.ErrorKind, PromptEvalCount: c.PromptEvalCount,
			PromptEvalCachedCount: c.PromptEvalCachedCount, EvalCount: c.EvalCount,
			LoadDurationMS: c.LoadDuration.Milliseconds(), PromptEvalDurationMS: c.PromptEvalDuration.Milliseconds(),
			EvalDurationMS: c.EvalDuration.Milliseconds(), TotalDurationMS: c.TotalDuration.Milliseconds(),
			WallMS: c.Wall.Milliseconds(), DoneReason: c.DoneReason,
		}
		if keepOutput(calls, i) {
			run.Output = c.Output
		}
		out = append(out, run)
	}
	return out
}

// keepOutput decide la decisión 5: se guarda el texto si el modelo no paró solo
// (done_reason vino y no es «stop»), si no pasa llm.ExtractJSON, o si la siguiente
// llamada del mismo tipo en el caso lleva otra temperatura (el reintento). El
// registrador no sabe qué rechazó quien llama: en el reintento de DigestChunk, que
// repite A1 antes de A2, también se guarda la A1 primera aunque fuera buena.
func keepOutput(calls []llm.ModelCall, i int) bool {
	c := calls[i]
	if c.Output == "" {
		return false
	}
	if c.DoneReason != "" && c.DoneReason != "stop" {
		return true
	}
	if _, err := llm.ExtractJSON(c.Output); err != nil {
		return true
	}
	for _, next := range calls[i+1:] {
		if next.Kind == c.Kind {
			return next.Temperature != c.Temperature
		}
	}
	return false
}

// callSummaryRow es la fila de un tipo de llamada. Los tokens y la velocidad salen de
// las respondidas (2xx decodificadas); el reloj, de todas; los repeat_limit van aparte.
type callSummaryRow struct {
	Kind             string   `json:"kind"`
	Calls            int      `json:"calls"`
	Answered         int      `json:"answered"`
	PromptEvalMedian float64  `json:"prompt_eval_median"`
	PromptEvalMax    int      `json:"prompt_eval_max"`
	CachedMedian     *float64 `json:"prompt_eval_cached_median,omitempty"`
	EvalMedian       float64  `json:"eval_median"`
	EvalP95          int      `json:"eval_p95"`
	EvalMax          int      `json:"eval_max"`
	// EvalStopP95 y EvalStopMax: la salida de las que pararon solas (done_reason
	// «stop»), la base del tope por tipo de la HU-MINT.1; una cortada por longitud
	// mide el tope, no lo que el modelo quería escribir.
	EvalStopP95         int            `json:"eval_stop_p95"`
	EvalStopMax         int            `json:"eval_stop_max"`
	EvalTokensPerSecMed float64        `json:"eval_tokens_per_s_median"`
	LoadMaxMS           int64          `json:"load_max_ms"`
	WallP95MS           int64          `json:"wall_p95_ms"`
	WallMaxMS           int64          `json:"wall_max_ms"`
	DoneReasons         map[string]int `json:"done_reasons,omitempty"`
	RepeatLimit         int            `json:"repeat_limit"`
	OtherFailures       int            `json:"other_failures"`
}

// summarizeCalls arma la tabla por tipo, en el orden fijo de llm.CallKinds (un tipo
// fuera de la lista va al final), y su versión en Markdown.
func summarizeCalls(perCase ...[]modelCallRun) ([]callSummaryRow, string) {
	byKind := map[string][]modelCallRun{}
	for _, calls := range perCase {
		for _, c := range calls {
			byKind[c.Kind] = append(byKind[c.Kind], c)
		}
	}
	var order []string
	for _, k := range llm.CallKinds() {
		if _, ok := byKind[string(k)]; ok {
			order = append(order, string(k))
		}
	}
	var extra []string
	for k := range byKind {
		if !isKnownKind(k) {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	order = append(order, extra...)

	rows := make([]callSummaryRow, 0, len(order))
	for _, k := range order {
		rows = append(rows, summarizeKind(k, byKind[k]))
	}
	return rows, callSummaryMarkdown(rows)
}

func isKnownKind(k string) bool {
	for _, known := range llm.CallKinds() {
		if string(known) == k {
			return true
		}
	}
	return false
}

func summarizeKind(kind string, calls []modelCallRun) callSummaryRow {
	row := callSummaryRow{Kind: kind, Calls: len(calls)}
	var prompt, cached, eval, evalStop, speed []float64
	var wall []float64
	for _, c := range calls {
		wall = append(wall, float64(c.WallMS))
		if c.LoadDurationMS > row.LoadMaxMS {
			row.LoadMaxMS = c.LoadDurationMS
		}
		switch {
		case c.ErrorKind == llm.CallErrorRepeatLimit:
			row.RepeatLimit++
			continue
		case c.ErrorKind != "":
			row.OtherFailures++
			continue
		}
		row.Answered++
		prompt = append(prompt, float64(c.PromptEvalCount))
		eval = append(eval, float64(c.EvalCount))
		if c.DoneReason == "stop" {
			evalStop = append(evalStop, float64(c.EvalCount))
		}
		if c.PromptEvalCachedCount != nil {
			cached = append(cached, float64(*c.PromptEvalCachedCount))
		}
		if c.EvalDurationMS > 0 {
			speed = append(speed, float64(c.EvalCount)/(float64(c.EvalDurationMS)/1000))
		}
		if c.DoneReason != "" {
			if row.DoneReasons == nil {
				row.DoneReasons = map[string]int{}
			}
			row.DoneReasons[c.DoneReason]++
		}
	}
	row.PromptEvalMedian = median(prompt)
	row.PromptEvalMax = int(maxOf(prompt))
	if len(cached) > 0 {
		m := median(cached)
		row.CachedMedian = &m
	}
	row.EvalMedian = median(eval)
	row.EvalP95 = int(p95(eval))
	row.EvalMax = int(maxOf(eval))
	row.EvalStopP95 = int(p95(evalStop))
	row.EvalStopMax = int(maxOf(evalStop))
	row.EvalTokensPerSecMed = math.Round(median(speed)*10) / 10
	row.WallP95MS = int64(p95(wall))
	row.WallMaxMS = int64(maxOf(wall))
	return row
}

// median: el valor central; con un número par, la media de los dos centrales.
func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := sortedCopy(v)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// p95 por rango más cercano: el valor en la posición ceil(0,95·n) de la lista ordenada.
func p95(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := sortedCopy(v)
	idx := int(math.Ceil(0.95*float64(len(s)))) - 1
	return s[idx]
}

func maxOf(v []float64) float64 {
	m := 0.0
	for _, x := range v {
		if x > m {
			m = x
		}
	}
	return m
}

func sortedCopy(v []float64) []float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s
}

func callSummaryMarkdown(rows []callSummaryRow) string {
	var b strings.Builder
	b.WriteString("Llamadas a Ollama por tipo (tokens y velocidad sobre las respondidas; reloj sobre todas; p95 por rango más cercano).\n\n")
	b.WriteString("| Tipo | Llamadas | Respondidas | Entrada (mediana / máx) | Caché (mediana) | Salida (mediana / p95 / máx) | Salida con stop (p95 / máx) | Salida tok/s (mediana) | Carga máx (ms) | Reloj p95 / máx (ms) | done_reason | repeat_limit | Otros fallos |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		cached := "—"
		if r.CachedMedian != nil {
			cached = fmt.Sprintf("%.0f", *r.CachedMedian)
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %.0f / %d | %s | %.0f / %d / %d | %d / %d | %.1f | %d | %d / %d | %s | %d | %d |\n",
			r.Kind, r.Calls, r.Answered, r.PromptEvalMedian, r.PromptEvalMax, cached,
			r.EvalMedian, r.EvalP95, r.EvalMax, r.EvalStopP95, r.EvalStopMax, r.EvalTokensPerSecMed, r.LoadMaxMS,
			r.WallP95MS, r.WallMaxMS, orDash(typeCounts(r.DoneReasons)), r.RepeatLimit, r.OtherFailures)
	}
	return b.String()
}

// ollamaPSModel es lo que /api/ps dice de un modelo cargado (decisión 9): cuánto está
// en la GPU (size_vram) y el contexto efectivo.
type ollamaPSModel struct {
	Name          string `json:"name"`
	Model         string `json:"model"`
	Size          int64  `json:"size"`
	SizeVRAM      int64  `json:"size_vram"`
	ContextLength int    `json:"context_length"`
	ExpiresAt     string `json:"expires_at"`
}

// fetchOllamaPS consulta /api/ps; solo lee.
func fetchOllamaPS(baseURL string, timeout time.Duration) ([]ollamaPSModel, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var ps struct {
		Models []ollamaPSModel `json:"models"`
	}
	if err := getJSON(ctx, &http.Client{Timeout: timeout}, strings.TrimRight(baseURL, "/")+"/api/ps", &ps); err != nil {
		return nil, err
	}
	return ps.Models, nil
}

// ollamaPS es lo de /api/ps al terminar la corrida, para la cabecera. Si falla, la
// corrida se guarda igual, sin el campo, y se dice por stderr.
func (r *callRecorder) ollamaPS() []ollamaPSModel {
	if r == nil || len(r.psURLs) == 0 {
		return nil
	}
	var all []ollamaPSModel
	for _, u := range r.psURLs {
		models, err := fetchOllamaPS(u, 15*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aviso: /api/ps en %s no respondió, se omite ese host: %v\n", u, err)
			continue
		}
		all = append(all, models...)
	}
	if len(all) == 0 {
		return nil
	}
	return all
}
