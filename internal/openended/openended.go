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

// Steps son las llamadas al modelo del carril por criterios. El flujo de revisión pasa
// unas respaldadas por el motor: sus pasos extract_ideas y check_criterion llevan los
// intentos, la temperatura del reintento y la revalidación del veredicto.
//   - ExtractIdeas devuelve las ideas; degraded=true dice que la extracción se agotó y el
//     carril sigue con la respuesta cruda. Un error detiene la corrección.
//   - CheckCriterion devuelve un veredicto ya revalidado; un error detiene la corrección
//     y los criterios siguientes no se piden.
type Steps interface {
	ExtractIdeas(ctx context.Context, req llm.ExtractIdeasRequest) (ideas []string, degraded bool, err error)
	CheckCriterion(ctx context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error)
}

// Grade extrae las ideas del alumno (1 llamada, D-045.9) y luego comprueba cada
// criterio con una llamada binaria, agregando el resultado de forma determinista: 1
// (extracción) + len(Criteria) pasos, en ese orden. La extracción es AYUDA: si se agota
// o sale vacía, se cae al juicio contra la respuesta cruda y el resultado lo marca
// (Ideas). Un error de un paso detiene la corrección y se propaga envuelto: nunca
// cuenta como «no cumple».
func Grade(ctx context.Context, steps Steps, in GradeInput) (llm.ReviewResult, error) {
	lang := in.Language
	if lang == "" {
		lang = "es"
	}

	// F4 (D-045.9): descomponer la prosa del alumno en ideas atómicas ANTES de comparar,
	// para bajarle la dificultad al juicio compuesto que reprobaba el Caso 2 (Go
	// descompone → el LLM decide chiquito). Fallback seguro: extracción agotada o vacía
	// ⇒ ideas nil ⇒ CheckCriterion juzga la respuesta cruda como antes de F4.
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
