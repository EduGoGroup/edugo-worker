package materialpipeline

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/EduGoGroup/edugo-worker/internal/assessmentimport"
)

// Issue es un problema puntual de validación de un contrato del pipeline.
type Issue struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

func (i Issue) String() string { return fmt.Sprintf("[%s] %s", i.Field, i.Reason) }

// ValidationError agrupa todos los Issue detectados. Su Error() los serializa para
// diagnóstico en logs/harness.
type ValidationError struct {
	Issues []Issue
}

func (e *ValidationError) Error() string {
	parts := make([]string, len(e.Issues))
	for i, iss := range e.Issues {
		parts[i] = iss.String()
	}
	return fmt.Sprintf("contrato del pipeline inválido (%d problemas): %s", len(e.Issues), strings.Join(parts, "; "))
}

// ValidateChunkArtifacts parsea raw y lo valida contra ChunkArtifactsV1 (D-043.4).
// Devuelve los artefactos parseados y, si hay problemas, un *ValidationError. El primer
// valor es útil aun ante error salvo que el JSON no parsee. NO juzga el contenido: solo
// forma/cardinalidades.
func ValidateChunkArtifacts(raw []byte) (*ChunkArtifactsV1, error) {
	var a ChunkArtifactsV1
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, &ValidationError{Issues: []Issue{{
			Field:  "<json>",
			Reason: "no es JSON válido del contrato: " + err.Error(),
		}}}
	}

	var issues []Issue

	if a.Version != SupportedVersion {
		issues = append(issues, Issue{"version", fmt.Sprintf("versión %d no soportada (soportada: %d)", a.Version, SupportedVersion)})
	}

	if len(a.MainIdeas) < 1 {
		issues = append(issues, Issue{"main_ideas", "requiere al menos 1 idea principal"})
	}
	for i, idea := range a.MainIdeas {
		if strings.TrimSpace(idea) == "" {
			issues = append(issues, Issue{fmt.Sprintf("main_ideas[%d]", i), "no puede estar vacío"})
		}
	}
	// secondary_ideas puede venir vacío u omitido; si trae elementos, ninguno en blanco.
	for i, idea := range a.SecondaryIdeas {
		if strings.TrimSpace(idea) == "" {
			issues = append(issues, Issue{fmt.Sprintf("secondary_ideas[%d]", i), "no puede estar vacío"})
		}
	}

	if strings.TrimSpace(a.ChunkTopic) == "" {
		issues = append(issues, Issue{"chunk_topic", "obligatorio (no puede estar vacío)"})
	}

	if len(issues) > 0 {
		return &a, &ValidationError{Issues: issues}
	}
	return &a, nil
}

// ValidateCandidatePayload parsea raw y lo valida contra CandidatePayloadV1 (D-043.5),
// alineado al contrato import v1 (038): tipo de pregunta válido, cardinalidad de opciones
// por tipo y correct_answer polimórfico (escalar/array). Devuelve la candidata parseada y,
// si hay problemas, un *ValidationError. NO juzga el contenido: solo forma/cardinalidades.
func ValidateCandidatePayload(raw []byte) (*CandidatePayloadV1, error) {
	var c CandidatePayloadV1
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, &ValidationError{Issues: []Issue{{
			Field:  "<json>",
			Reason: "no es JSON válido del contrato: " + err.Error(),
		}}}
	}

	var issues []Issue

	if c.Version != SupportedVersion {
		issues = append(issues, Issue{"version", fmt.Sprintf("versión %d no soportada (soportada: %d)", c.Version, SupportedVersion)})
	}

	if strings.TrimSpace(c.QuestionText) == "" {
		issues = append(issues, Issue{"question_text", "no puede estar vacío"})
	}

	if _, ok := validCandidateTypes[c.QuestionType]; !ok {
		issues = append(issues, Issue{"question_type", fmt.Sprintf("tipo desconocido %q", c.QuestionType)})
		// Sin tipo válido no tiene sentido validar opciones/correct_answer.
		if len(issues) > 0 {
			return &c, &ValidationError{Issues: issues}
		}
		return &c, nil
	}

	// Las mismas reglas que el editor de learning: una candidata que no las cumple rechazaría
	// la evaluación entera al entregarla.
	for _, broken := range assessmentimport.CheckOptions(c.QuestionType, c.Options) {
		issues = append(issues, Issue(broken))
	}
	for _, broken := range assessmentimport.CheckCorrectAnswer(c.QuestionType, c.Options, c.CorrectAnswer) {
		issues = append(issues, Issue(broken))
	}

	// source_ideas es opcional; si trae elementos, ninguno en blanco.
	for i, idea := range c.SourceIdeas {
		if strings.TrimSpace(idea) == "" {
			issues = append(issues, Issue{fmt.Sprintf("source_ideas[%d]", i), "no puede estar vacío"})
		}
	}

	if len(issues) > 0 {
		return &c, &ValidationError{Issues: issues}
	}
	return &c, nil
}
