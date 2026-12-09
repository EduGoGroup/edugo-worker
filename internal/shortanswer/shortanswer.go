// Package shortanswer implementa el carril de corrección TRITURADO de respuestas
// cortas cuando la pregunta trae un prep con content_kind=list (plan 042 F3c,
// D-042.10). En vez de mandar los dos strings completos al LLM y confiar en un juicio
// global, matchea el CONJUNTO de ítems del prep contra la respuesta del alumno y solo
// escala al LLM —una llamada BINARIA por par— los ítems que el match determinista no
// resolvió. El veredicto se recompone en Go, binario como el contrato F4 del plan 040:
// todos los ítems presentes ⇒ correct/1.0; falta alguno ⇒ incorrect/0.0.
//
// Desde el plan 045 (F3) la comparación vive en el módulo compartido
// `edugo-shared/textmatch`: la fase determinista es un SetMatcher con cascada
// exacto→fuzzy (rescata typos de lo correcto —"whastapp"≈"whatsapp"— SIN gastar LLM),
// y el escalado orquesta las llamadas de par con las primitivas de textmatch para
// conservar el modelo de costo del worker (≤1 llamada por ítem faltante, D-045.5).
package shortanswer

import (
	"context"
	"fmt"
	"strings"

	"github.com/EduGoGroup/edugo-shared/textmatch"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// GradeInput es la entrada del carril triturado: la pregunta y respuesta del alumno
// más los ítems del prep (normalizados + verbatim). Items ya viene normalizado por el
// contrato; textmatch re-normaliza al comparar (no confía en que el LLM que produjo el
// prep cumplió al pie de la letra).
type GradeInput struct {
	QuestionText  string
	StudentAnswer string
	// Items son los elementos esperados normalizados (del prep, content_kind=list).
	Items []string
	// ItemsVerbatim son los mismos elementos tal cual los escribió el profesor; se
	// usan para el prompt del par (legible) y el feedback (qué faltó). Puede venir
	// desalineado/corto: verbatimAt cae al ítem normalizado si falta.
	ItemsVerbatim []string
	// Language del feedback (default "es").
	Language string
}

// PairJudge asks the model for the binary equivalence of ONE pair. The review flow passes
// one backed by the engine: its judge_pair step carries the attempts, the retry
// temperature and the verdict revalidation. An error stops grading and Grade returns it
// wrapped, without reinterpreting it.
type PairJudge interface {
	JudgePair(ctx context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error)
}

// llmPairStrategy adapts the pair judge to the textmatch.Strategy interface (D-045.5):
// this way semantic judgment is "one more strategy" (injected, DIP) without textmatch
// depending on infra/network. It is NOT put in the SetMatcher cascade —that would fire
// the LLM for every candidate of every item—; the worker invokes it by hand in the
// escalation phase, once per missing item.
type llmPairStrategy struct {
	judge        PairJudge
	questionText string
	language     string
}

// Name identifica la estrategia (procedencia en Result.Strategy).
func (llmPairStrategy) Name() string { return "llm-pair" }

// Compare asks the judge for the binary equivalence of the pair and maps it to a
// textmatch.Result: VerdictCorrect ⇒ Match/1.0, anything else ⇒ NoMatch/0.0. The verdict
// already arrives revalidated by the step; its error is propagated as is.
func (s llmPairStrategy) Compare(ctx context.Context, expected, candidate string) (textmatch.Result, error) {
	res, err := s.judge.JudgePair(ctx, llm.PairEquivalenceRequest{
		QuestionText: s.questionText,
		Expected:     expected,
		Candidate:    candidate,
		Language:     s.language,
	})
	if err != nil {
		return textmatch.Result{}, err
	}
	if res.Verdict == llm.VerdictCorrect {
		return textmatch.Result{Outcome: textmatch.OutcomeMatch, Confidence: 1.0, Evidence: res.Feedback, Strategy: "llm-pair"}, nil
	}
	return textmatch.Result{Outcome: textmatch.OutcomeNoMatch, Confidence: 0.0, Evidence: res.Feedback, Strategy: "llm-pair"}, nil
}

// Grade runs the shredded lane and returns a BINARY ReviewResult. Flow in two phases
// (D-045.5), preserving the LLM cost:
//  1. Deterministic phase: SetMatcher(Lenient) with an exact→fuzzy cascade covers the
//     items that appear verbatim or with recoverable typos, WITHOUT a single model call.
//  2. Escalation phase: for each UNCOVERED item the candidate pool is built from the
//     leftover tokens, the best one is chosen by edit distance (ranking only) and ONE
//     binary call is made to the LLM. No leftover candidate ⇒ the item is missing, with no
//     call (no guessing).
//  3. Recomposition: all items present ⇒ correct/1.0; any missing ⇒
//     incorrect/0.0 with feedback on what was missing.
//
// A judge error on a pair stops grading and is propagated wrapped: the following pairs
// are not requested.
func Grade(ctx context.Context, judge PairJudge, in GradeInput) (llm.ReviewResult, error) {
	lang := in.Language
	if lang == "" {
		lang = "es"
	}

	// Fase 1 — determinista (exacto + fuzzy), sin LLM. Policy Lenient: los sobrantes
	// del alumno ("el famoso") no penalizan; solo importa cubrir los ítems esperados.
	det := textmatch.NewCascade(textmatch.Exact{}, textmatch.NewFuzzy(0))
	rep, err := textmatch.NewSetMatcher(det, textmatch.PolicyLenient).MatchAnswer(ctx, in.Items, in.StudentAnswer)
	if err != nil {
		// Las estrategias deterministas nunca devuelven error; se propaga por defensa.
		return llm.ReviewResult{}, fmt.Errorf("match determinista de ítems: %w", err)
	}

	// Fase 2 — escalado LLM sobre los tokens sobrantes de la fase 1. rep.Leftover son
	// índices de token base no consumidos; con ellos se arma un pool de candidatos
	// (tokens + n-gramas hasta el ítem más largo) que se ofrece a los ítems faltantes.
	tokens := textmatch.SplitTokens(in.StudentAnswer)
	leftoverToks := make([]string, len(rep.Leftover))
	for k, idx := range rep.Leftover {
		leftoverToks[k] = tokens[idx]
	}
	maxItemLen := 1
	for _, item := range in.Items {
		if n := len(textmatch.SplitTokens(item)); n > maxItemLen {
			maxItemLen = n
		}
	}
	cands := textmatch.GenerateCandidates(leftoverToks, maxItemLen)
	usedCand := make([]bool, len(leftoverToks))
	pair := llmPairStrategy{judge: judge, questionText: in.QuestionText, language: lang}

	var missing []string // verbatim de los ítems ausentes (para el feedback)
	for i := range in.Items {
		if rep.Covered[i] {
			continue
		}
		best, ok := bestCandidate(textmatch.Normalize(in.Items[i]), cands, usedCand)
		if !ok {
			// Sin candidato sobrante que ofrecer: el ítem falta, sin gastar una llamada.
			missing = append(missing, verbatimAt(in, i))
			continue
		}
		r, err := pair.Compare(ctx, verbatimAt(in, i), best.Text)
		if err != nil {
			return llm.ReviewResult{}, fmt.Errorf("par equivalencia (ítem %q vs %q): %w", in.Items[i], best.Text, err)
		}
		if r.Outcome == textmatch.OutcomeMatch {
			// Marca los tokens del candidato usados para no reofrecerlos a otro ítem.
			for k := best.Start; k < best.End; k++ {
				usedCand[k] = true
			}
		} else {
			missing = append(missing, verbatimAt(in, i))
		}
	}

	if len(missing) == 0 {
		return llm.ReviewResult{
			Verdict:  llm.VerdictCorrect,
			Score:    1.0,
			Feedback: "Respuesta correcta: se identificaron todos los elementos esperados.",
		}, nil
	}
	return llm.ReviewResult{
		Verdict:  llm.VerdictIncorrect,
		Score:    0.0,
		Feedback: fmt.Sprintf("Respuesta incompleta: faltó mencionar %s.", strings.Join(missing, ", ")),
	}, nil
}

// bestCandidate devuelve el candidato sobrante (span no usado) más parecido al ítem por
// distancia de edición, o ok=false si no queda ninguno. Solo ELIGE a quién preguntar;
// la decisión de equivalencia la toma el LLM. Empate ⇒ el primero (los candidatos ya
// vienen en orden estable de GenerateCandidates) para que el carril sea determinista.
func bestCandidate(item string, cands []textmatch.Candidate, used []bool) (textmatch.Candidate, bool) {
	best := -1
	bestDist := -1
	for idx, c := range cands {
		if spanUsed(used, c) {
			continue
		}
		d := textmatch.EditDistance(item, c.Text)
		if best == -1 || d < bestDist {
			best = idx
			bestDist = d
		}
	}
	if best == -1 {
		return textmatch.Candidate{}, false
	}
	return cands[best], true
}

// spanUsed indica si algún token del rango del candidato ya fue consumido por otro ítem.
func spanUsed(used []bool, c textmatch.Candidate) bool {
	for k := c.Start; k < c.End; k++ {
		if used[k] {
			return true
		}
	}
	return false
}

// verbatimAt devuelve el verbatim del ítem i; si ItemsVerbatim viene corto o vacío en
// esa posición, cae al ítem normalizado (nunca devuelve vacío para no romper prompt/
// feedback).
func verbatimAt(in GradeInput, i int) string {
	if i < len(in.ItemsVerbatim) {
		if v := strings.TrimSpace(in.ItemsVerbatim[i]); v != "" {
			return v
		}
	}
	if i < len(in.Items) {
		return in.Items[i]
	}
	return ""
}
