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

// relevanceScorer is the LLM provider subset that scores relevance (reduce pass 2,
// D-044.3). It is not part of llm.LLMProvider (specific to the 044 lane); concrete
// providers (ollama/api) implement it and are type-asserted here for pass 2.
type relevanceScorer interface {
	ScoreRelevance(ctx context.Context, req llm.RelevanceRequest) (llm.RelevanceResult, error)
}

// cachingChunkTextResolver wraps GetChunkText with an in-memory per-chunk_id cache to
// avoid re-fetching the same chunk during a reduce run (multiple candidates share one
// chunk). The local_only verbatim lock (D-044.4, only active when RelevanceMode="api")
// is its sole consumer; in the default local mode the cache remains empty. Because
// chunk_id values are unique per material, reusing the resolver across jobs never mixes
// text; the cache is not cleared per job (acceptable since it only grows in opt-in api
// mode). Safe for concurrent use.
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

	// La sección ya viene validada (Config.Validate al cargar) y con el máximo, el
	// mínimo y la fusión derivados de sus porcentajes del objetivo (AR-PDF.1). El
	// extractor recibe el mismo tope de tamaño que la descarga (factory).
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

// buildMaterialReducePasses constructs the four reduce passes (phase 2) with the
// initialized dependencies and the worker flow engine.
func (b *ResourceBuilder) buildMaterialReducePasses(
	materialLane LaneExecutors,
	mpCfg config.MaterialPipelineConfig,
	eng *flow.Engine,
	genCause flow.Translator,
	embCause flow.Translator,
) material.ReducePasses {
	var localScorer relevanceScorer = materialLane.Generate
	// The API provider is optional (RelevanceMode="api"); if absent or without
	// ScoreRelevance, relevance falls back to local per candidate without breaking the lane.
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
				// Intentionally nil (ficha minor 8): in relevance_mode=api, API errors map via
				// flow.FromError to flow.CauseUnknown (1 retry, unscored) instead of falling back
				// to Ollama's LocalCause.
				APICause: nil,
			},
			relevanceCfg,
			b.logger,
		),
		Quality:                reduce.NewQualityPass(b.learningPipelineClient, b.logger),
		Selection:              reduce.NewSelectionPass(b.learningPipelineClient, b.learningPipelineClient, b.logger),
		TargetQuestionsDefault: mpCfg.TargetQuestionsDefault,
	}
}
