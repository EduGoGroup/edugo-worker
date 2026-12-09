package bootstrap

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
)

const materialHeartbeatInterval = time.Minute

// relevanceScorer es el subconjunto de un provider LLM que puntúa relevancia (pasada 2
// del reduce, D-044.3). NO está en llm.LLMProvider (es propio del carril 044); los
// providers concretos (ollama/api) lo satisfacen. Se asserta desde el mapa de providers
// —cuyo tipo estático es llm.LLMProvider, sin ScoreRelevance— para pasarlo a la pasada 2.
type relevanceScorer interface {
	ScoreRelevance(ctx context.Context, req llm.RelevanceRequest) (llm.RelevanceResult, error)
}

// cachingChunkTextResolver envuelve GetChunkText con una caché en memoria por chunk_id
// para no re-pedir el mismo trozo dentro de una corrida del reduce (varias candidatas
// nacen del mismo chunk y comparten su texto). El candado verbatim local_only (D-044.4,
// solo activo en RelevanceMode="api") es su único consumidor: en el default local la
// caché nunca se puebla. Los chunk_id son únicos por material, así que reusar el resolver
// entre jobs no mezcla textos; la caché no se vacía por job (aceptable: solo crece en
// modo api, opt-in). Seguro para uso concurrente.
type cachingChunkTextResolver struct {
	client *m2m.LearningPipelineClient
	mu     sync.Mutex
	cache  map[string]string
}

func (r *cachingChunkTextResolver) ChunkText(ctx context.Context, chunkID string) (string, error) {
	r.mu.Lock()
	if text, ok := r.cache[chunkID]; ok {
		r.mu.Unlock()
		return text, nil
	}
	r.mu.Unlock()

	text, err := r.client.GetChunkText(ctx, chunkID)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	r.cache[chunkID] = text
	r.mu.Unlock()
	return text, nil
}

func hostProbe(h *HostRuntime) readiness.ProbeFunc {
	if h == nil {
		return nil
	}
	return h.Probe
}

func (b *ResourceBuilder) registerMaterialFlow() error {
	if b.flowEngine == nil {
		return fmt.Errorf("flow engine required before registering material flow")
	}
	materialLane, err := b.Lane("material")
	if err != nil || materialLane.Generate == nil || materialLane.Embed == nil {
		return fmt.Errorf("material lane executors required before registering material flow")
	}

	mpCfg := b.config.GetMaterialPipelineConfigWithDefaults()
	chunkCfg := chunking.Config{
		TargetWords:         mpCfg.ChunkTargetWords,
		MaxWords:            mpCfg.ChunkMaxWords,
		MinWords:            mpCfg.ChunkMinWords,
		MergeThresholdWords: mpCfg.ChunkMergeThresholdWords,
	}

	genProbe := hostProbe(materialLane.Host)
	embProbe := hostProbe(materialLane.EmbedHost)
	genCause := ollama.NewTranslator(genProbe, materialLane.Generate)
	embCause := ollama.NewTranslator(embProbe, nil)
	learningCause := m2m.NewTranslator()
	downloadCause := m2m.NewDownloadTranslator()
	pdfCause := pdf.NewTranslator()

	reducePasses := b.buildMaterialReducePasses(materialLane, mpCfg, b.flowEngine, genCause, embCause)

	b.processorRegistry.Register(material.New(material.Config{
		Engine:            b.flowEngine,
		Settings:          b.settingsClient,
		Store:             b.learningPipelineClient,
		Extractor:         b.pdfExtractor,
		Download:          m2m.DownloadFile,
		Provider:          materialLane.Generate,
		Reduce:            reducePasses,
		ChunkConfig:       chunkCfg,
		DownloadMaxBytes:  mpCfg.DownloadMaxBytes,
		HeartbeatInterval: materialHeartbeatInterval,
		SettingsCause:     learningCause,
		LearningCause:     learningCause,
		DownloadCause:     downloadCause,
		PDFCause:          pdfCause,
		GenerateCause:     genCause,
		Running:           material.NewRunning(),
		Logger:            b.logger,
	}))
	return nil
}

// buildMaterialReducePasses construye las cuatro pasadas del reduce (fase 2) con las
// dependencias ya inicializadas y el motor de flujo del worker.
func (b *ResourceBuilder) buildMaterialReducePasses(
	materialLane LaneExecutors,
	mpCfg config.MaterialPipelineConfig,
	eng *flow.Engine,
	genCause flow.Translator,
	embCause flow.Translator,
) material.ReducePasses {
	var localScorer relevanceScorer = materialLane.Generate
	// El provider por API es opcional (RelevanceMode="api"); si falta o no puntúa, la
	// relevancia cae a local por candidata sin romper el carril.
	var apiScorer relevanceScorer
	if b.apiProvider != nil {
		if s, ok := b.apiProvider.(relevanceScorer); ok {
			apiScorer = s
		} else {
			b.logger.Warn("provider LLM por API no implementa ScoreRelevance; relevancia mode=api caerá a local")
		}
	}

	chunkResolver := &cachingChunkTextResolver{client: b.learningPipelineClient, cache: map[string]string{}}

	dedupeCfg := reduce.Config{DupHigh: mpCfg.DedupeHigh, DupLow: mpCfg.DedupeLow}
	relevanceCfg := reduce.RelevanceConfig{
		RelevanceMin:      mpCfg.RelevanceMin,
		Mode:              mpCfg.RelevanceMode,
		VerbatimMaxWords:  mpCfg.VerbatimMaxWords,
		RelevanceMaxIdeas: mpCfg.RelevanceMaxIdeas,
	}

	return material.ReducePasses{
		Dedupe: reduce.NewDedupePass(
			b.learningPipelineClient,
			materialLane.Embed,
			materialLane.Generate,
			reduce.EngineConfig{
				Engine:     eng,
				Flow:       material.Kind,
				EmbedCause: embCause,
				JudgeCause: genCause,
			},
			dedupeCfg,
			b.logger,
		),
		Relevance: reduce.NewRelevancePass(
			b.learningPipelineClient,
			localScorer,
			apiScorer,
			chunkResolver,
			reduce.RelevanceEngine{
				Engine:     eng,
				Flow:       material.Kind,
				LocalCause: genCause,
				APICause:   nil,
			},
			relevanceCfg,
			b.logger,
		),
		Quality:                reduce.NewQualityPass(b.learningPipelineClient, b.logger),
		Selection:              reduce.NewSelectionPass(b.learningPipelineClient, b.learningPipelineClient, b.logger),
		TargetQuestionsDefault: mpCfg.TargetQuestionsDefault,
	}
}
