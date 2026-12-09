// Package openended implementa el carril de corrección POR CRITERIOS de las preguntas
// abiertas cuando la pregunta trae un prep con criteria (plan 042 F4b, D-042.10). En
// vez de un juicio global del LLM, comprueba CADA criterio con una llamada binaria
// («¿la respuesta cumple X? correct|incorrect») y AGREGA el veredicto+score de forma
// DETERMINISTA en Go, anclada a las mismas escalas del prompt open_ended actual.
//
// La agregación (aggregate) es pura y unit-testeada aparte; solo las comprobaciones
// de criterio consultan al provider.
package openended

import (
	"context"
	"fmt"
	"strings"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// GradeInput es la entrada del carril por criterios: la pregunta y respuesta del
// alumno más los criterios verificables del prep (≥1).
type GradeInput struct {
	QuestionText   string
	ExpectedAnswer string
	StudentAnswer  string
	// Criteria son los criterios verificables del prep (open_ended). Una llamada
	// binaria por criterio.
	Criteria []string
	// Language del feedback (default "es").
	Language string
	// Logger opcional para avisar el fallback de extracción de ideas (D-045.9). nil =
	// sin log; la extracción es AYUDA, su falla no cambia el veredicto.
	Logger logger.Logger
}

// Steps are the model calls of the per-criterion lane. The review flow passes ones backed
// by the engine: its extract_ideas and check_criterion steps carry the attempts, the retry
// temperature and the verdict revalidation.
//   - ExtractIdeas returns the ideas; degraded=true says the extraction was exhausted and
//     the lane continues with the raw answer. An error stops grading.
//   - CheckCriterion returns an already revalidated verdict; an error stops grading and
//     the following criteria are not requested.
type Steps interface {
	ExtractIdeas(ctx context.Context, req llm.ExtractIdeasRequest) (ideas []string, degraded bool, err error)
	CheckCriterion(ctx context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error)
}

// Grade extracts the student's ideas (1 call, D-045.9) and then checks each criterion
// with a binary call, aggregating the result deterministically: 1 (extraction) +
// len(Criteria) steps, in that order. The extraction is a HELP: if it is exhausted or
// comes back empty, it falls back to judging against the raw answer and the result marks
// it (Ideas). A step error stops grading and is propagated wrapped: it never counts as
// «no cumple» (criterion not met).
func Grade(ctx context.Context, steps Steps, in GradeInput) (llm.ReviewResult, error) {
	lang := in.Language
	if lang == "" {
		lang = "es"
	}

	// F4 (D-045.9): break the student's prose into atomic ideas BEFORE comparing, to lower
	// the difficulty of the compound judgment that failed Case 2 (Go decomposes → the LLM
	// makes small decisions). Safe fallback: exhausted or empty extraction ⇒ nil ideas ⇒
	// CheckCriterion judges the raw answer as before F4.
	ideas, degraded, err := steps.ExtractIdeas(ctx, llm.ExtractIdeasRequest{
		QuestionText:  in.QuestionText,
		StudentAnswer: in.StudentAnswer,
		Language:      lang,
	})
	if err != nil {
		return llm.ReviewResult{}, fmt.Errorf("extrayendo ideas: %w", err)
	}
	ideasOutcome := llm.IdeasUsed
	switch {
	case degraded:
		logExtractFallback(in.Logger, "extracción de ideas falló, se corrige con la respuesta cruda")
		ideas = nil
		ideasOutcome = llm.IdeasFailed
	case len(ideas) == 0:
		logExtractFallback(in.Logger, "extracción de ideas vacía, se corrige con la respuesta cruda")
		ideas = nil
		ideasOutcome = llm.IdeasEmpty
	}

	var met, total int
	var unmet []string
	for _, c := range in.Criteria {
		crit := strings.TrimSpace(c)
		if crit == "" {
			continue
		}
		total++
		res, err := steps.CheckCriterion(ctx, llm.CriterionCheckRequest{
			QuestionText:   in.QuestionText,
			ExpectedAnswer: in.ExpectedAnswer,
			Criterion:      crit,
			StudentAnswer:  in.StudentAnswer,
			ExtractedIdeas: ideas,
			Language:       lang,
		})
		if err != nil {
			return llm.ReviewResult{}, fmt.Errorf("comprobando criterio %q: %w", crit, err)
		}
		if res.Verdict == llm.VerdictCorrect {
			met++
		} else {
			unmet = append(unmet, crit)
		}
	}

	result := aggregate(met, total, unmet)
	result.Ideas = ideasOutcome
	return result, nil
}

// aggregate recompone el veredicto+score global a partir de cuántos criterios se
// cumplieron (plan 042 F4b). Decisión de agregación (documentada): la proporción de
// criterios cumplidos se ancla a las escalas del prompt open_ended actual
// (incorrect 0.0–0.2 / partial 0.3–0.7 / correct 0.8–1.0):
//   - 0 cumplidos            → incorrect, score 0.0
//   - todos cumplidos        → correct,   score 1.0
//   - parcial (0<p<1)        → partial,   score 0.3 + 0.4·p (queda dentro de 0.3–0.7)
//
// Sin criterios (total==0) el carril no aplica; se devuelve incorrect/0 defensivo (el
// caller solo entra aquí con ≥1 criterio, pero no asumimos).
func aggregate(met, total int, unmet []string) llm.ReviewResult {
	if total == 0 {
		return llm.ReviewResult{
			Verdict:  llm.VerdictIncorrect,
			Score:    0.0,
			Feedback: "No hay criterios evaluables para esta pregunta.",
		}
	}

	switch met {
	case 0:
		return llm.ReviewResult{
			Verdict:  llm.VerdictIncorrect,
			Score:    0.0,
			Feedback: fmt.Sprintf("No se cumplió ninguno de los %d criterios esperados.", total),
		}
	case total:
		return llm.ReviewResult{
			Verdict:  llm.VerdictCorrect,
			Score:    1.0,
			Feedback: fmt.Sprintf("Respuesta correcta: cumple los %d criterios esperados.", total),
		}
	default:
		p := float64(met) / float64(total)
		score := 0.3 + 0.4*p
		return llm.ReviewResult{
			Verdict:  llm.VerdictPartial,
			Score:    score,
			Feedback: fmt.Sprintf("Respuesta parcial: cumple %d de %d criterios. Faltó: %s.", met, total, strings.Join(unmet, "; ")),
		}
	}
}

// logExtractFallback avisa (si hay logger) que la extracción de ideas no aportó y la
// corrección sigue con la respuesta cruda (D-045.9). nil-safe: sin logger no hace nada.
// El error de extracción NUNCA se propaga como fallo del intento (es AYUDA, no ruta
// crítica); solo se registra.
func logExtractFallback(log logger.Logger, msg string) {
	if log == nil {
		return
	}
	log.Warn(msg)
}
