package processor

// material_pipeline_phase1.go — el trabajo de UN trozo en la fase 1 del carril
// material→evaluación: las dos llamadas al modelo (A «lee», B «pregunta»), sus
// reintentos por calidad, el aislamiento del trozo envenenado y la validación de lo
// que se persiste. El bucle que recorre los trozos y los estados del job viven en
// material_pipeline_processor.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// maxSummaryWords es el techo de palabras del summary encadenable de la llamada A
// (D-043.7): escrito para otro modelo, mínimo en tokens. Un summary más largo se trata
// como salida no válida del LLM (transitorio), nunca se persiste.
const maxSummaryWords = 120

// Política de resiliencia de las dos llamadas del LLM (plan 043). Ante una salida
// DEGENERADA (summary vacío, JSON sin cierre, listas con ítems vacíos) la llamada se
// reintenta con un jitter de temperatura antes de rendirse. Solo la CALIDAD activa el
// reintento; los fallos de INFRA (Ollama caído/timeout/5xx) siguen siendo transitorios
// (reintento del evento / DLQ), sin reintento in-processor. La misma política gobierna la
// fase A (digest) y cada llamada de la fase B (propuesta por tipo): ambas envuelven sus errores de
// parseo con llm.ErrLLMQuality para distinguir calidad de infra. El 500 con que Ollama
// corta un bucle de repetición del modelo es CALIDAD: el proveedor ya lo trae con el
// sentinel (HU-IA.9).
const (
	// llmQualityRetries son los reintentos in-processor de una llamada del LLM ante un
	// fallo de CALIDAD (1 reintento ⇒ 2 intentos totales).
	llmQualityRetries = 1
	// llmRetryTemperature es la temperatura del muestreo SOLO en el/los reintento(s):
	// temp 0 (greedy) repite la misma basura, un poco de jitter desatasca la salida.
	llmRetryTemperature = 0.3
)

// ErrInvalidChunkArtifacts marca artefactos/summary del LLM que no cumplen el contrato
// v1. Se trata como fallo del provider (transitorio): reintentar puede dar una salida
// válida; NUNCA se persiste una salida malformada (envenenaría la generación posterior).
var ErrInvalidChunkArtifacts = errors.New("artefactos del chunk inválidos (no cumplen el contrato v1)")

// processChunk ejecuta las llamadas del pipeline para un chunk (A "lee", B "pregunta"
// por tipo), valida las salidas contra el contrato v1 ANTES de persistir y guarda
// summary + artefactos + candidatas válidas. Su contrato de continuidad:
//   - Fase A resiliente: un fallo de CALIDAD del digest se reintenta con jitter de
//     temperatura y, si persiste, AÍSLA el chunk (failed) y devuelve nil para seguir con
//     el siguiente; un fallo de INFRA sube intacto (transitorio → reintento del evento).
//   - Fase B tolerante: si ningún tipo deja candidatas válidas NO es fatal: los
//     artefactos SÍ son válidos, se persisten sin candidatas y se continúa.
//   - Un 409 en el PUT (chunk ya cerrado por redelivery) también devuelve nil (continuar).
//
// Jamás se persiste una salida malformada del LLM (envenenaría la generación posterior).
func (p *MaterialPipelineProcessor) processChunk(ctx context.Context, jobID string, chunk *m2m.NextChunk) error {
	// A ("leer") con reintento por calidad y aislamiento del envenenado.
	digest, artifactsJSON, err := p.digestWithQualityRetry(ctx, jobID, chunk)
	if err != nil {
		return err
	}
	if digest == nil {
		// Chunk aislado (failed) o carrera 409 al aislarlo: no hay fase B, se continúa.
		return nil
	}

	// B ("preguntar"): una llamada por tipo, SOLO con los artefactos (nunca el texto
	// crudo), cada una con su reintento por calidad, y el consolidador en Go
	// (material_pipeline_propose.go). Un tipo agotado NO tumba el evento ni a los otros
	// tipos; un fallo de INFRA sube transitorio.
	kept, err := p.proposeByType(ctx, jobID, chunk, digest.Artifacts)
	if err != nil {
		return err
	}
	// El verificador (D2): una inferencia por candidata consolidada; la que no sale de
	// las ideas no se guarda (material_pipeline_verify.go).
	kept, err = p.verifyCandidates(ctx, jobID, chunk, digest.Artifacts, kept)
	if err != nil {
		return err
	}
	valid := toPayloads(kept)

	// Persistir. 409 = el chunk ya lo cerró otro worker (redelivery): no es fallo, se
	// continúa al siguiente.
	summary := digest.Summary
	if err := p.pipeline.SaveChunkArtifacts(ctx, chunk.ChunkID, &summary, artifactsJSON, valid); err != nil {
		if errors.Is(err, m2m.ErrPipelineConflict) {
			p.logger.Info("chunk ya cerrado por otro worker (409 en el PUT), se continúa al siguiente",
				"chunk_id", chunk.ChunkID, "job_id", jobID)
			return nil
		}
		return fmt.Errorf("persistiendo los artefactos del chunk %s: %w", chunk.ChunkID, err)
	}

	p.logger.Info("chunk procesado (fase 1): artefactos + candidatas persistidos",
		"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq,
		"candidatas_validas", len(valid), "provider", p.provider.Name())
	return nil
}

// digestWithQualityRetry ejecuta la fase A ("leer") con la política de resiliencia del
// carril: hasta digestQualityRetries reintentos ante un fallo de CALIDAD (el reintento
// aplica digestRetryTemperature como jitter) y, si el chunk sigue degenerado tras
// agotarlos, lo AÍSLA (failed vía M2M) para continuar con el siguiente. Contrato de
// retorno:
//   - (digest≠nil, artifactsJSON, nil) → éxito: procesar la fase B.
//   - (nil, nil, nil) → chunk aislado (o carrera 409 al aislarlo): continuar SIN fase B.
//   - (nil, nil, err) → fallo de INFRA (del digest o al marcar failed): transitorio, sube.
func (p *MaterialPipelineProcessor) digestWithQualityRetry(ctx context.Context, jobID string, chunk *m2m.NextChunk) (*llm.DigestChunkResult, json.RawMessage, error) {
	var lastQualityErr error
	for attempt := 0; attempt <= llmQualityRetries; attempt++ {
		var tempOverride *float64
		if attempt > 0 {
			t := llmRetryTemperature
			tempOverride = &t
			p.logger.Warn("digest del chunk falló por calidad del LLM; se reintenta con jitter de temperatura",
				"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq,
				"intento", attempt+1, "temp_retry", llmRetryTemperature, "motivo", lastQualityErr.Error())
		}

		digest, artifactsJSON, err := p.attemptDigest(ctx, jobID, chunk, tempOverride)
		if err == nil {
			return digest, artifactsJSON, nil
		}
		if !isQualityFailure(err) {
			// INFRA (Ollama caído/timeout/5xx): transitorio, sube sin reintento in-processor.
			return nil, nil, err
		}
		lastQualityErr = err
	}

	// Agotados los reintentos y el chunk sigue degenerado: aislarlo y continuar.
	if err := p.isolatePoisonedChunk(ctx, jobID, chunk, lastQualityErr); err != nil {
		return nil, nil, err
	}
	return nil, nil, nil
}

// attemptDigest ejecuta UNA pasada de la llamada A: digest del LLM → normalización de
// listas → validación de artefactos y summary contra el contrato v1. Devuelve el digest
// (con sus artefactos ya normalizados) y su serialización lista para persistir. El error
// viene CLASIFICADO: los de CALIDAD (parseo/JSON de DigestChunk vía llm.ErrLLMQuality;
// artefactos que no cumplen el contrato tras normalizar o summary inválido vía
// ErrInvalidChunkArtifacts) permiten distinguirlos de los de INFRA, que suben sin
// sentinel. tempOverride, si != nil, fuerza la temperatura solo en esta pasada.
func (p *MaterialPipelineProcessor) attemptDigest(ctx context.Context, jobID string, chunk *m2m.NextChunk, tempOverride *float64) (*llm.DigestChunkResult, json.RawMessage, error) {
	digest, err := p.provider.DigestChunk(ctx, llm.DigestChunkInput{
		ChunkText:   chunk.ChunkText,
		PrevSummary: chunk.PrevSummary,
		Language:    materialLanguage,
		Temperature: tempOverride,
	})
	if err != nil {
		// El provider ya distingue calidad (llm.ErrLLMQuality) de infra (sin sentinel);
		// el envoltorio preserva errors.Is.
		return nil, nil, fmt.Errorf("LLM leyendo el chunk %s (job %s): %w", chunk.ChunkID, jobID, err)
	}

	// Normalización previa a validar: filtra ítems vacíos de las listas de ideas (salida
	// degenerada intermitente del modelo). NO afloja el contrato: si main_ideas queda
	// vacía tras filtrar, la validación de abajo falla igual.
	digest.Artifacts = materialpipeline.NormalizeChunkArtifacts(digest.Artifacts)

	artifactsJSON, err := digest.Artifacts.Marshal()
	if err != nil {
		return nil, nil, fmt.Errorf("serializando artefactos del chunk %s: %w: %v", chunk.ChunkID, ErrInvalidChunkArtifacts, err)
	}
	if _, verr := materialpipeline.ValidateChunkArtifacts(artifactsJSON); verr != nil {
		p.logger.Warn("artefactos del chunk inválidos tras normalizar, se descartan (no se persisten)",
			"chunk_id", chunk.ChunkID, "job_id", jobID, "provider", p.provider.Name(), "motivo", verr.Error())
		return nil, nil, fmt.Errorf("validando artefactos del chunk %s: %w: %v", chunk.ChunkID, ErrInvalidChunkArtifacts, verr)
	}
	if verr := validateSummary(digest.Summary); verr != nil {
		p.logger.Warn("summary del chunk inválido, se descarta (no se persiste)",
			"chunk_id", chunk.ChunkID, "job_id", jobID, "provider", p.provider.Name(), "motivo", verr.Error())
		return nil, nil, fmt.Errorf("validando summary del chunk %s: %w: %v", chunk.ChunkID, ErrInvalidChunkArtifacts, verr)
	}
	return digest, artifactsJSON, nil
}

// isQualityFailure distingue un fallo de CALIDAD del LLM (salida degenerada: parseo/JSON,
// artefactos que no cumplen el contrato, summary inválido, o el 500 del bucle de repetición
// que el proveedor ya marca con llm.ErrLLMQuality) de uno de INFRA (Ollama caído, timeout,
// cualquier otro HTTP 5xx). Solo la calidad activa el reintento con jitter y el aislamiento
// del chunk; la infra sigue subiendo como transitorio (reintento del evento / DLQ intactos).
func isQualityFailure(err error) bool {
	return errors.Is(err, llm.ErrLLMQuality) || errors.Is(err, ErrInvalidChunkArtifacts)
}

// isolatePoisonedChunk marca el chunk como failed en learning (M2M) y devuelve nil para
// CONTINUAR con el siguiente, en vez de tumbar el evento entero por un solo trozo que el
// modelo no logra digerir con calidad ni al reintentar. El job cierra igual: los chunks
// failed no vuelven a salir de GetNextPendingChunk. Un 409 (el chunk ya está done: carrera)
// se trata como benigno y también continúa; un fallo de INFRA al marcar failed se PROPAGA
// como transitorio (no se traga un error de infraestructura al aislar).
func (p *MaterialPipelineProcessor) isolatePoisonedChunk(ctx context.Context, jobID string, chunk *m2m.NextChunk, cause error) error {
	const reason = "digest del LLM sin calidad tras reintento"
	if err := p.pipeline.MarkChunkFailed(ctx, chunk.ChunkID, reason); err != nil {
		if errors.Is(err, m2m.ErrPipelineConflict) {
			p.logger.Info("el chunk ya estaba cerrado al intentar aislarlo (409), se continúa al siguiente",
				"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq)
			return nil
		}
		return fmt.Errorf("aislando el chunk envenenado %s (job %s): %w", chunk.ChunkID, jobID, err)
	}
	p.logger.Warn("chunk envenenado aislado (marcado failed) tras reintento por calidad; se continúa con el siguiente",
		"chunk_id", chunk.ChunkID, "job_id", jobID, "seq", chunk.Seq, "motivo", cause.Error())
	return nil
}

// validateSummary comprueba el summary encadenable de la llamada A: no vacío y ≤120
// palabras (D-043.7). Un summary fuera de rango es salida no válida del LLM.
func validateSummary(summary string) error {
	s := strings.TrimSpace(summary)
	if s == "" {
		return errors.New("summary vacío")
	}
	if n := len(strings.Fields(s)); n > maxSummaryWords {
		return fmt.Errorf("summary de %d palabras excede el máximo de %d", n, maxSummaryWords)
	}
	return nil
}
