package processor

// material_pipeline_propose.go — la fase B («preguntar») de un trozo, partida por tipo
// (HU-WORKER.5, ADR 0052): una llamada por tipo de pregunta, cada una con su reintento
// de calidad, y el consolidador en Go. Un tipo agotado no se lleva a los otros: el trozo
// se queda sin preguntas solo si fallan los cinco.

import (
	"context"
	"fmt"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// proposeByType pide los cinco tipos en su orden fijo, junta lo que devolvieron y lo
// pasa por el consolidador. Un fallo de CALIDAD que agota los intentos de un tipo deja
// ese tipo sin candidatas y se sigue con el siguiente; un fallo de INFRA sube intacto
// (transitorio → reintento del evento), como hoy.
func (p *MaterialPipelineProcessor) proposeByType(ctx context.Context, jobID string, chunk *m2m.NextChunk, artifacts materialpipeline.ChunkArtifactsV1) ([]materialpipeline.ConsolidatedCandidate, error) {
	types := llm.ProposeQuestionTypes()
	batches := make([]materialpipeline.ProposedBatch, 0, len(types))
	var exhausted []string
	for _, qt := range types {
		cands, ok, err := p.proposeTypeWithQualityRetry(ctx, jobID, chunk, artifacts, qt)
		if err != nil {
			return nil, err
		}
		if !ok {
			exhausted = append(exhausted, qt)
			continue
		}
		batches = append(batches, materialpipeline.ProposedBatch{RequestedType: qt, Candidates: cands})
	}

	kept, discarded := materialpipeline.Consolidate(batches)
	for _, d := range discarded {
		p.logger.Warn("candidata descartada por el consolidador (contrato o tipo distinto del pedido)",
			"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq,
			"tipo_pedido", d.RequestedType, "idx", d.Index, "tipo", d.QuestionType, "motivo", d.Reason)
	}
	if len(exhausted) == len(types) {
		p.logger.Warn("los cinco tipos de «preguntar» agotaron sus intentos; se persisten artefactos sin candidatas y se continúa (no se marca failed)",
			"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq)
	} else if len(exhausted) > 0 {
		p.logger.Warn("tipos de «preguntar» agotados en el trozo; los demás siguen",
			"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq, "tipos", exhausted)
	}
	return kept, nil
}

// proposeTypeWithQualityRetry ejecuta la llamada de UN tipo con la política de siempre:
// hasta llmQualityRetries reintentos con jitter de temperatura ante un fallo de CALIDAD
// (salida no parseable, bucle de repetición, corte por longitud). Devuelve:
//   - (candidatas, true, nil): la llamada respondió; la lista puede venir vacía y vacío
//     NO es un fallo (no se reintenta).
//   - (nil, false, nil): el tipo agotó sus intentos por calidad.
//   - (nil, false, err): fallo de INFRA, sube.
func (p *MaterialPipelineProcessor) proposeTypeWithQualityRetry(ctx context.Context, jobID string, chunk *m2m.NextChunk, artifacts materialpipeline.ChunkArtifactsV1, questionType string) ([]materialpipeline.CandidatePayloadV1, bool, error) {
	var lastQualityErr error
	for attempt := 0; attempt <= llmQualityRetries; attempt++ {
		var tempOverride *float64
		if attempt > 0 {
			t := llmRetryTemperature
			tempOverride = &t
			p.logger.Warn("«preguntar» de un tipo falló por calidad del LLM; se reintenta con jitter de temperatura",
				"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq, "tipo", questionType,
				"intento", attempt+1, "temp_retry", llmRetryTemperature, "motivo", lastQualityErr.Error())
		}
		cands, err := p.provider.ProposeQuestions(ctx, llm.ProposeQuestionsInput{
			Artifacts:    artifacts,
			QuestionType: questionType,
			Language:     materialLanguage,
			Temperature:  tempOverride,
		})
		if err == nil {
			return cands, true, nil
		}
		if !isQualityFailure(err) {
			return nil, false, fmt.Errorf("LLM proponiendo preguntas %s del chunk %s (job %s): %w", questionType, chunk.ChunkID, jobID, err)
		}
		lastQualityErr = err
	}
	p.logger.Warn("«preguntar» de un tipo sin calidad tras reintento; el tipo queda sin candidatas",
		"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq, "tipo", questionType, "motivo", lastQualityErr.Error())
	return nil, false, nil
}

// toPayloads pasa las candidatas consolidadas a la forma que se persiste.
func toPayloads(cands []materialpipeline.ConsolidatedCandidate) []m2m.CandidatePayload {
	out := make([]m2m.CandidatePayload, len(cands))
	for i, c := range cands {
		out[i] = m2m.CandidatePayload{Payload: c.Raw}
	}
	return out
}
