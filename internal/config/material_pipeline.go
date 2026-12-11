package config

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Valores por defecto del carril material→evaluación (plan 043 F2, plan 044, AR-PDF.1).
// Son los mismos que están escritos en config/config.yaml; un test comprueba que coinciden.
//
// Los del troceo encarnan D-043.6, recalibrados por la evidencia H2 (2026-07-18): con
// gemma4:e4b los trozos de ~650 palabras degeneraban el resumen (52 % de éxito por
// trozo) y ~300 lo subió a 71 %. Cambiarlos pide repetir la medida (ADR 0048).
const (
	DefaultMaterialDownloadMaxBytes int64 = 100 * 1024 * 1024
	DefaultChunkTargetWords               = 300
	// Los tres porcentajes del troceo son del objetivo (chunk_target_words) y se
	// redondean al entero más cercano: con 300 dan exactamente 400, 200 y 80.
	DefaultChunkMaxPercent        = 133.33
	DefaultChunkMinPercent        = 66.67
	DefaultChunkMergePercent      = 26.67
	DefaultDedupeHigh             = 0.93
	DefaultDedupeLow              = 0.50
	DefaultRelevanceMin           = 0.4
	DefaultRelevanceMode          = "local"
	DefaultVerbatimMaxWords       = 25
	DefaultRelevanceMaxIdeas      = 50
	DefaultTargetQuestionsDefault = 20
	// The page images (AR-PDF.4) are off by default: off, the worker runs no new program.
	DefaultImagesRenderDPI   = 100
	DefaultImagesPageTimeout = 10 * time.Second
)

// Reasonable bounds of the page images settings: below the minimum dpi a page is not
// legible, above the maximum it weighs too much; the timeout is per page.
const (
	MinImagesRenderDPI   = 50
	MaxImagesRenderDPI   = 300
	MinImagesPageTimeout = time.Second
	MaxImagesPageTimeout = 2 * time.Minute
)

// ErrInvalidMaterialPipeline marca una sección material_pipeline con la que el worker no
// puede correr: no arranca. El mensaje nombra la clave y su variable.
var ErrInvalidMaterialPipeline = errors.New("invalid material_pipeline config")

// MaterialPipelineConfig configura el carril material→evaluación (plan 043 F2): el tope
// de descarga del PDF y los parámetros del porcionado determinista (D-043.6), más los
// umbrales de la reducción (plan 044). Cero o ausente es el valor por defecto.
//
// El troceo apunta a ChunkTargetWords, corta antes de ChunkMaxWords, no corta por debajo
// de ChunkMinWords, y un resto por debajo de ChunkMergeThresholdWords se fusiona con el
// trozo anterior. Los tres últimos salen de ChunkTargetWords por sus porcentajes salvo
// que se fijen a mano: un valor > 0 en palabras gana a su porcentaje.
type MaterialPipelineConfig struct {
	// DownloadMaxBytes es el único tope de tamaño del PDF: lo usan la descarga y el
	// extractor. Un archivo mayor se rechaza como permanente (no reintenta).
	DownloadMaxBytes int64 `mapstructure:"download_max_bytes"`
	// ChunkTargetWords es el tamaño objetivo (en palabras) de cada trozo.
	ChunkTargetWords int `mapstructure:"chunk_target_words"`
	// ChunkMaxPercent, ChunkMinPercent y ChunkMergePercent derivan ChunkMaxWords,
	// ChunkMinWords y ChunkMergeThresholdWords de ChunkTargetWords.
	ChunkMaxPercent   float64 `mapstructure:"chunk_max_percent"`
	ChunkMinPercent   float64 `mapstructure:"chunk_min_percent"`
	ChunkMergePercent float64 `mapstructure:"chunk_merge_percent"`
	// ChunkMaxWords es el techo duro de palabras por trozo (corte forzado).
	ChunkMaxWords int `mapstructure:"chunk_max_words"`
	// ChunkMinWords es el piso de palabras por trozo antes de que un encabezado corte.
	ChunkMinWords int `mapstructure:"chunk_min_words"`
	// ChunkMergeThresholdWords: un resto final por debajo de este umbral se fusiona con
	// el trozo anterior en lugar de quedar como un trozo diminuto.
	ChunkMergeThresholdWords int `mapstructure:"chunk_merge_threshold_words"`
	// DedupeHigh es el umbral de coseno (embeddings) a partir del cual dos candidatas
	// son duplicadas SIN gastar LLM (pasada 1 de dedupe, D-044.2). Calibrado en el
	// arnés F1b con pares reales en español.
	DedupeHigh float64 `mapstructure:"dedupe_high"`
	// DedupeLow es el umbral de coseno por debajo del cual dos candidatas son DISTINTAS
	// sin gastar LLM. [DedupeLow, DedupeHigh) es la zona gris que juzga el LLM.
	DedupeLow float64 `mapstructure:"dedupe_low"`
	// RelevanceMin es la puntuación (pasada 2 de relevancia, D-044.3) bajo la cual una
	// candidata se descarta. Escala 0..1: 0 = no se responde; ~0.5 = periférica; ~1 = central.
	RelevanceMin float64 `mapstructure:"relevance_min"`
	// RelevanceMode es el proveedor del paso de relevancia: "local" | "api" (D-044.4).
	// Una candidata local_only usa SIEMPRE el proveedor local aunque el modo sea "api".
	RelevanceMode string `mapstructure:"relevance_mode"`
	// VerbatimMaxWords es el candado local_only (D-044.4): una candidata que cite
	// literalmente MÁS de este número de palabras seguidas de su trozo nunca sale por API.
	VerbatimMaxWords int `mapstructure:"verbatim_max_words"`
	// RelevanceMaxIdeas es el tope de ideas del agregado global del job que la pasada 2
	// muestrea para el prompt de cada candidata (además de sus source_ideas). Acota el
	// contexto del juez local (bug de escala CONASET).
	RelevanceMaxIdeas int `mapstructure:"relevance_max_ideas"`
	// TargetQuestionsDefault es el cupo de la selección final (pasada 4, D-044.5) cuando
	// el job no expone `target_questions` (learning no lo publica por M2M).
	TargetQuestionsDefault int `mapstructure:"target_questions_default"`
	// ImagesEnabled turns on the images of each page (AR-PDF.4): the extractor renders
	// every page of the range with pdftoppm and lists its embedded images with
	// pdfimages (Poppler). They are only counted and logged; nothing reaches the model.
	// Off (the default), no program runs; on without Poppler, the worker does not start.
	ImagesEnabled bool `mapstructure:"images_enabled"`
	// ImagesRenderDPI is the resolution of the rendered page.
	ImagesRenderDPI int `mapstructure:"images_render_dpi"`
	// ImagesPageTimeout caps the time the programs may take on one page; past it the
	// page is left without images and the extraction goes on.
	ImagesPageTimeout time.Duration `mapstructure:"images_page_timeout"`
}

// GetMaterialPipelineConfigWithDefaults devuelve la sección con sus valores por defecto
// y los tamaños del troceo derivados. No valida: lo hace Config.Validate al arrancar,
// así que un worker en marcha nunca tiene una sección incoherente.
func (c *Config) GetMaterialPipelineConfigWithDefaults() MaterialPipelineConfig {
	resolved, _ := c.MaterialPipeline.resolve()
	return resolved
}

// Resolve aplica los valores por defecto, deriva los tamaños del troceo de sus
// porcentajes y valida la sección. El error envuelve ErrInvalidMaterialPipeline y
// nombra la clave.
func (m MaterialPipelineConfig) Resolve() (MaterialPipelineConfig, error) {
	resolved, origin := m.resolve()
	if err := resolved.validate(origin); err != nil {
		return MaterialPipelineConfig{}, err
	}
	return resolved, nil
}

// chunkOrigin dice, de cada tamaño derivable, si se fijó a mano.
type chunkOrigin struct {
	maxFixed, minFixed, mergeFixed bool
}

func (m MaterialPipelineConfig) resolve() (MaterialPipelineConfig, chunkOrigin) {
	r := m
	if r.DownloadMaxBytes == 0 {
		r.DownloadMaxBytes = DefaultMaterialDownloadMaxBytes
	}
	if r.ChunkTargetWords == 0 {
		r.ChunkTargetWords = DefaultChunkTargetWords
	}
	r.ChunkMaxPercent = orFloat(r.ChunkMaxPercent, DefaultChunkMaxPercent)
	r.ChunkMinPercent = orFloat(r.ChunkMinPercent, DefaultChunkMinPercent)
	r.ChunkMergePercent = orFloat(r.ChunkMergePercent, DefaultChunkMergePercent)

	origin := chunkOrigin{
		maxFixed:   r.ChunkMaxWords != 0,
		minFixed:   r.ChunkMinWords != 0,
		mergeFixed: r.ChunkMergeThresholdWords != 0,
	}
	if !origin.maxFixed {
		r.ChunkMaxWords = percentOf(r.ChunkTargetWords, r.ChunkMaxPercent)
	}
	if !origin.minFixed {
		r.ChunkMinWords = percentOf(r.ChunkTargetWords, r.ChunkMinPercent)
	}
	if !origin.mergeFixed {
		r.ChunkMergeThresholdWords = percentOf(r.ChunkTargetWords, r.ChunkMergePercent)
	}

	r.DedupeHigh = orFloat(r.DedupeHigh, DefaultDedupeHigh)
	r.DedupeLow = orFloat(r.DedupeLow, DefaultDedupeLow)
	r.RelevanceMin = orFloat(r.RelevanceMin, DefaultRelevanceMin)
	if r.RelevanceMode == "" {
		r.RelevanceMode = DefaultRelevanceMode
	}
	r.VerbatimMaxWords = orInt(r.VerbatimMaxWords, DefaultVerbatimMaxWords)
	r.RelevanceMaxIdeas = orInt(r.RelevanceMaxIdeas, DefaultRelevanceMaxIdeas)
	r.TargetQuestionsDefault = orInt(r.TargetQuestionsDefault, DefaultTargetQuestionsDefault)
	r.ImagesRenderDPI = orInt(r.ImagesRenderDPI, DefaultImagesRenderDPI)
	if r.ImagesPageTimeout == 0 {
		r.ImagesPageTimeout = DefaultImagesPageTimeout
	}
	return r, origin
}

// percentOf devuelve el percent % de words, redondeado al entero más cercano.
func percentOf(words int, percent float64) int {
	return int(math.Round(float64(words) * percent / 100))
}

func orFloat(v, def float64) float64 {
	if v == 0 {
		return def
	}
	return v
}

func orInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func (m MaterialPipelineConfig) validate(origin chunkOrigin) error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrInvalidMaterialPipeline}, args...)...)
	}

	if m.DownloadMaxBytes < 0 {
		return invalid("%s debe ser positivo", mpKey("download_max_bytes", m.DownloadMaxBytes))
	}
	if m.ChunkTargetWords < 0 {
		return invalid("%s debe ser positivo", mpKey("chunk_target_words", m.ChunkTargetWords))
	}
	for _, p := range []struct {
		key   string
		value float64
	}{
		{"chunk_max_percent", m.ChunkMaxPercent},
		{"chunk_min_percent", m.ChunkMinPercent},
		{"chunk_merge_percent", m.ChunkMergePercent},
	} {
		if p.value < 0 {
			return invalid("%s debe ser positivo", mpKey(p.key, p.value))
		}
	}

	maxLabel := m.chunkLabel("chunk_max_words", m.ChunkMaxWords, origin.maxFixed, "chunk_max_percent", m.ChunkMaxPercent)
	minLabel := m.chunkLabel("chunk_min_words", m.ChunkMinWords, origin.minFixed, "chunk_min_percent", m.ChunkMinPercent)
	mergeLabel := m.chunkLabel("chunk_merge_threshold_words", m.ChunkMergeThresholdWords, origin.mergeFixed,
		"chunk_merge_percent", m.ChunkMergePercent)
	targetLabel := mpKey("chunk_target_words", m.ChunkTargetWords)

	switch {
	case m.ChunkMaxWords <= 0:
		return invalid("%s debe ser positivo", maxLabel)
	case m.ChunkMinWords <= 0:
		return invalid("%s debe ser positivo", minLabel)
	case m.ChunkMergeThresholdWords <= 0:
		return invalid("%s debe ser positivo", mergeLabel)
	case m.ChunkTargetWords > m.ChunkMaxWords:
		return invalid("%s no puede superar %s", targetLabel, maxLabel)
	case m.ChunkMinWords > m.ChunkTargetWords:
		return invalid("%s no puede superar %s", minLabel, targetLabel)
	case m.ChunkMergeThresholdWords > m.ChunkMinWords:
		return invalid("%s no puede superar %s", mergeLabel, minLabel)
	}

	return m.validateReduce(invalid)
}

func (m MaterialPipelineConfig) validateReduce(invalid func(string, ...any) error) error {
	for _, t := range []struct {
		key   string
		value float64
	}{
		{"dedupe_high", m.DedupeHigh},
		{"dedupe_low", m.DedupeLow},
		{"relevance_min", m.RelevanceMin},
	} {
		if t.value < 0 || t.value > 1 {
			return invalid("%s debe estar entre 0 y 1", mpKey(t.key, t.value))
		}
	}
	if m.DedupeLow > m.DedupeHigh {
		return invalid("%s no puede superar %s", mpKey("dedupe_low", m.DedupeLow), mpKey("dedupe_high", m.DedupeHigh))
	}
	if m.RelevanceMode != "local" && m.RelevanceMode != "api" {
		return invalid("%s debe ser \"local\" o \"api\"", mpKey("relevance_mode", fmt.Sprintf("%q", m.RelevanceMode)))
	}
	for _, n := range []struct {
		key   string
		value int
	}{
		{"verbatim_max_words", m.VerbatimMaxWords},
		{"relevance_max_ideas", m.RelevanceMaxIdeas},
		{"target_questions_default", m.TargetQuestionsDefault},
	} {
		if n.value < 0 {
			return invalid("%s debe ser positivo", mpKey(n.key, n.value))
		}
	}
	return m.validateImages(invalid)
}

// validateImages checks the page images settings also when they are off, so that
// turning them on never reveals a bad value.
func (m MaterialPipelineConfig) validateImages(invalid func(string, ...any) error) error {
	if m.ImagesRenderDPI < MinImagesRenderDPI || m.ImagesRenderDPI > MaxImagesRenderDPI {
		return invalid("%s debe estar entre %d y %d", mpKey("images_render_dpi", m.ImagesRenderDPI),
			MinImagesRenderDPI, MaxImagesRenderDPI)
	}
	if m.ImagesPageTimeout < MinImagesPageTimeout || m.ImagesPageTimeout > MaxImagesPageTimeout {
		return invalid("%s debe estar entre %s y %s", mpKey("images_page_timeout", m.ImagesPageTimeout),
			MinImagesPageTimeout, MaxImagesPageTimeout)
	}
	return nil
}

// chunkLabel nombra un tamaño del troceo y de dónde sale: fijado a mano (con su
// variable) o derivado de su porcentaje.
func (m MaterialPipelineConfig) chunkLabel(key string, words int, fixed bool, percentKey string, percent float64) string {
	if fixed {
		return mpKey(key, words)
	}
	return fmt.Sprintf("material_pipeline.%s=%d (sale de material_pipeline.%s=%v sobre chunk_target_words=%d; %s)",
		key, words, percentKey, percent, m.ChunkTargetWords, materialPipelineBindings["material_pipeline."+percentKey])
}

// mpKey escribe una clave de la sección con su valor y su variable de entorno.
func mpKey(key string, value any) string {
	return fmt.Sprintf("material_pipeline.%s=%v (%s)", key, value, materialPipelineBindings["material_pipeline."+key])
}
