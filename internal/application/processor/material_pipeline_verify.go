package processor

// material_pipeline_verify.go — el verificador de candidatas de un trozo (HU-WORKER.5,
// D2 paso 2, R-120): después del consolidador, una inferencia por candidata que decide
// si la respuesta marcada sale de las ideas del trozo. La rechazada no se guarda y queda
// en el log, entera; la que el verificador no logra juzgar pasa, contada como «sin
// verificar».

import (
	"context"
	"fmt"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// verifyCandidates llama al verificador una vez por candidata (más su reintento) y
// devuelve las que se quedan, en su orden. Un fallo de INFRA sube intacto.
func (p *MaterialPipelineProcessor) verifyCandidates(ctx context.Context, jobID string, chunk *m2m.NextChunk, artifacts materialpipeline.ChunkArtifactsV1, cands []materialpipeline.ConsolidatedCandidate) ([]materialpipeline.ConsolidatedCandidate, error) {
	ideas := append(append([]string{}, artifacts.MainIdeas...), artifacts.SecondaryIdeas...)
	kept := make([]materialpipeline.ConsolidatedCandidate, 0, len(cands))
	var rejected, unverified int
	for i, c := range cands {
		verdict, ok, err := p.verifyWithQualityRetry(ctx, jobID, chunk, ideas, c.Candidate)
		if err != nil {
			return nil, err
		}
		switch {
		case !ok:
			unverified++
			p.logger.Warn("el verificador no decidió tras reintento; la candidata pasa sin verificar",
				"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq, "idx", i, "tipo", c.Candidate.QuestionType)
			kept = append(kept, c)
		case verdict == llm.VerifyUnsupported:
			rejected++
			p.logger.Warn("candidata rechazada por el verificador: su respuesta no sale de las ideas; no se guarda",
				"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq, "idx", i, "tipo", c.Candidate.QuestionType,
				"veredicto", string(verdict), "candidata", string(c.Raw))
		default:
			kept = append(kept, c)
		}
	}
	p.logger.Info("verificador del trozo terminado",
		"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq,
		"candidatas", len(cands), "rechazadas", rejected, "sin_verificar", unverified)
	return kept, nil
}

// verifyWithQualityRetry juzga UNA candidata con el reintento de calidad de siempre.
// Devuelve (veredicto, true, nil) si el verificador decidió; ("", false, nil) si su
// salida fue inválida en los dos intentos; ("", false, err) ante un fallo de INFRA.
func (p *MaterialPipelineProcessor) verifyWithQualityRetry(ctx context.Context, jobID string, chunk *m2m.NextChunk, ideas []string, cand materialpipeline.CandidatePayloadV1) (llm.VerifyVerdict, bool, error) {
	for attempt := 0; attempt <= llmQualityRetries; attempt++ {
		var tempOverride *float64
		if attempt > 0 {
			t := llmRetryTemperature
			tempOverride = &t
		}
		verdict, err := p.provider.VerifyCandidate(ctx, llm.VerifyCandidateRequest{
			Ideas:       ideas,
			Candidate:   cand,
			Language:    materialLanguage,
			Temperature: tempOverride,
		})
		if err == nil {
			return verdict, true, nil
		}
		if !isQualityFailure(err) {
			return "", false, fmt.Errorf("LLM verificando una candidata del chunk %s (job %s): %w", chunk.ChunkID, jobID, err)
		}
		p.logger.Warn("salida del verificador inválida",
			"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq, "intento", attempt+1, "motivo", err.Error())
	}
	return "", false, nil
}
