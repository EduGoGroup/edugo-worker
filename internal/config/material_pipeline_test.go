package config

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/chunking"
)

const repoConfigDir = "../../config"

func resolveOK(t *testing.T, m MaterialPipelineConfig) MaterialPipelineConfig {
	t.Helper()
	r, err := m.Resolve()
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return r
}

func chunkSizes(m MaterialPipelineConfig) [4]int {
	return [4]int{m.ChunkTargetWords, m.ChunkMaxWords, m.ChunkMinWords, m.ChunkMergeThresholdWords}
}

func TestMaterialPipeline_DefaultsDeriveTodaysChunkSizes(t *testing.T) {
	r := resolveOK(t, MaterialPipelineConfig{})

	if got, want := chunkSizes(r), [4]int{300, 400, 200, 80}; got != want {
		t.Fatalf("troceo por defecto: %v, se espera %v", got, want)
	}
	if r.DownloadMaxBytes != 100*1024*1024 || r.DedupeHigh != 0.93 || r.DedupeLow != 0.50 ||
		r.RelevanceMin != 0.4 || r.RelevanceMode != "local" || r.VerbatimMaxWords != 25 ||
		r.RelevanceMaxIdeas != 50 || r.TargetQuestionsDefault != 20 {
		t.Fatalf("los otros ocho valores cambiaron: %+v", r)
	}
	if got := (&Config{}).GetMaterialPipelineConfigWithDefaults(); got != r {
		t.Fatalf("GetMaterialPipelineConfigWithDefaults %+v difiere de Resolve %+v", got, r)
	}
}

// El paquete del troceo no tiene números propios: su DefaultConfig es el mismo juego.
func TestMaterialPipeline_DefaultsMatchChunkingDefaultConfig(t *testing.T) {
	r := resolveOK(t, MaterialPipelineConfig{})
	d := chunking.DefaultConfig()
	if got, want := chunkSizes(r), [4]int{d.TargetWords, d.MaxWords, d.MinWords, d.MergeThresholdWords}; got != want {
		t.Fatalf("config %v y chunking.DefaultConfig %v divergen", got, want)
	}
}

func TestMaterialPipeline_WordsFixedByHandWinOverPercent(t *testing.T) {
	r := resolveOK(t, MaterialPipelineConfig{ChunkMaxWords: 450, ChunkMinWords: 150, ChunkMergeThresholdWords: 60})
	if got, want := chunkSizes(r), [4]int{300, 450, 150, 60}; got != want {
		t.Fatalf("troceo fijado a mano: %v, se espera %v", got, want)
	}

	r = resolveOK(t, MaterialPipelineConfig{ChunkMinWords: 250})
	if got, want := chunkSizes(r), [4]int{300, 400, 250, 80}; got != want {
		t.Fatalf("solo el mínimo a mano: %v, se espera %v", got, want)
	}
}

func TestMaterialPipeline_RaisingTargetMovesTheOtherThree(t *testing.T) {
	r := resolveOK(t, MaterialPipelineConfig{ChunkTargetWords: 600})
	if got, want := chunkSizes(r), [4]int{600, 800, 400, 160}; got != want {
		t.Fatalf("objetivo 600: %v, se espera %v", got, want)
	}

	r = resolveOK(t, MaterialPipelineConfig{ChunkTargetWords: 600, ChunkMaxPercent: 150})
	if r.ChunkMaxWords != 900 {
		t.Fatalf("objetivo 600 al 150 %%: máximo %d, se espera 900", r.ChunkMaxWords)
	}
}

func TestMaterialPipeline_IncoherentConfigNamesTheKey(t *testing.T) {
	cases := []struct {
		name string
		cfg  MaterialPipelineConfig
		key  string
	}{
		{"mínimo mayor que el objetivo", MaterialPipelineConfig{ChunkMinWords: 350}, "chunk_min_words"},
		{"mínimo derivado mayor que el objetivo", MaterialPipelineConfig{ChunkMinPercent: 120, ChunkMaxPercent: 150}, "chunk_min_percent"},
		{"objetivo mayor que el máximo", MaterialPipelineConfig{ChunkMaxWords: 250}, "chunk_max_words"},
		{"máximo derivado menor que el objetivo", MaterialPipelineConfig{ChunkMaxPercent: 90}, "chunk_max_percent"},
		{"fusión mayor que el mínimo", MaterialPipelineConfig{ChunkMergeThresholdWords: 210}, "chunk_merge_threshold_words"},
		{"objetivo negativo", MaterialPipelineConfig{ChunkTargetWords: -1}, "chunk_target_words"},
		{"porcentaje negativo", MaterialPipelineConfig{ChunkMergePercent: -5}, "chunk_merge_percent"},
		{"palabras negativas", MaterialPipelineConfig{ChunkMaxWords: -400}, "chunk_max_words"},
		{"descarga negativa", MaterialPipelineConfig{DownloadMaxBytes: -1}, "download_max_bytes"},
		{"umbrales de duplicados cruzados", MaterialPipelineConfig{DedupeHigh: 0.4, DedupeLow: 0.6}, "dedupe_low"},
		{"umbral de duplicados fuera de 0..1", MaterialPipelineConfig{DedupeHigh: 1.5}, "dedupe_high"},
		{"relevancia negativa", MaterialPipelineConfig{RelevanceMin: -0.1}, "relevance_min"},
		{"modo de relevancia desconocido", MaterialPipelineConfig{RelevanceMode: "remote"}, "relevance_mode"},
		{"verbatim negativo", MaterialPipelineConfig{VerbatimMaxWords: -1}, "verbatim_max_words"},
		{"ideas negativas", MaterialPipelineConfig{RelevanceMaxIdeas: -1}, "relevance_max_ideas"},
		{"cupo negativo", MaterialPipelineConfig{TargetQuestionsDefault: -1}, "target_questions_default"},
		{"resolución negativa", MaterialPipelineConfig{ImagesRenderDPI: -100}, "images_render_dpi"},
		{"resolución bajo el mínimo", MaterialPipelineConfig{ImagesRenderDPI: 49}, "images_render_dpi"},
		{"resolución sobre el máximo", MaterialPipelineConfig{ImagesRenderDPI: 301}, "images_render_dpi"},
		{"tope por página negativo", MaterialPipelineConfig{ImagesPageTimeout: -time.Second}, "images_page_timeout"},
		{"tope por página bajo el mínimo", MaterialPipelineConfig{ImagesPageTimeout: 500 * time.Millisecond}, "images_page_timeout"},
		{"tope por página sobre el máximo", MaterialPipelineConfig{ImagesPageTimeout: 3 * time.Minute}, "images_page_timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.cfg.Resolve()
			if !errors.Is(err, ErrInvalidMaterialPipeline) {
				t.Fatalf("se esperaba ErrInvalidMaterialPipeline, llegó %v", err)
			}
			if !strings.Contains(err.Error(), "material_pipeline."+tc.key) {
				t.Fatalf("el mensaje no nombra material_pipeline.%s: %v", tc.key, err)
			}

			cfg := Config{MaterialPipeline: tc.cfg}
			cfg.Messaging.RabbitMQ.URL = "amqp://test"
			if err := cfg.Validate(); !errors.Is(err, ErrInvalidMaterialPipeline) {
				t.Fatalf("Config.Validate debía rechazarla, llegó %v", err)
			}
		})
	}
}

// Lo escrito en config/config.yaml es, campo a campo, lo mismo que los valores por
// defecto del código.
func TestMaterialPipeline_FileEqualsCodeDefaults(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	got, err := LoadMaterialPipeline(repoConfigDir)
	if err != nil {
		t.Fatalf("LoadMaterialPipeline: %v", err)
	}
	if want := (&Config{}).GetMaterialPipelineConfigWithDefaults(); got != want {
		t.Fatalf("config.yaml %+v difiere de los valores por defecto %+v", got, want)
	}
	if got.ChunkMaxPercent != DefaultChunkMaxPercent || got.ChunkMinPercent != DefaultChunkMinPercent ||
		got.ChunkMergePercent != DefaultChunkMergePercent {
		t.Fatalf("porcentajes del fichero: %v/%v/%v", got.ChunkMaxPercent, got.ChunkMinPercent, got.ChunkMergePercent)
	}
}

func TestMaterialPipeline_EnvironmentOverridesFile(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	t.Setenv("MATERIAL_PIPELINE_CHUNK_TARGET_WORDS", "450")
	t.Setenv("MATERIAL_PIPELINE_CHUNK_MERGE_PERCENT", "20")
	t.Setenv("MATERIAL_PIPELINE_RELEVANCE_MIN", "0.55")
	got, err := LoadMaterialPipeline(repoConfigDir)
	if err != nil {
		t.Fatalf("LoadMaterialPipeline: %v", err)
	}
	if want := [4]int{450, 600, 300, 90}; chunkSizes(got) != want {
		t.Fatalf("troceo con entorno: %v, se espera %v", chunkSizes(got), want)
	}
	if got.RelevanceMin != 0.55 {
		t.Fatalf("relevance_min con entorno: %v, se espera 0.55", got.RelevanceMin)
	}
}

func TestMaterialPipeline_ManualWordsByEnvironment(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	t.Setenv("MATERIAL_PIPELINE_CHUNK_MAX_WORDS", "420")
	got, err := LoadMaterialPipeline(repoConfigDir)
	if err != nil {
		t.Fatalf("LoadMaterialPipeline: %v", err)
	}
	if want := [4]int{300, 420, 200, 80}; chunkSizes(got) != want {
		t.Fatalf("máximo a mano por entorno: %v, se espera %v", chunkSizes(got), want)
	}
}

func TestMaterialPipeline_LoadFailsWithoutFile(t *testing.T) {
	dir := t.TempDir()
	_, err := LoadMaterialPipeline(dir)
	if err == nil || !strings.Contains(err.Error(), "config.yaml") || !strings.Contains(err.Error(), dir) {
		t.Fatalf("sin config.yaml debía fallar nombrando el fichero y dónde lo buscó, llegó %v", err)
	}
}

func TestMaterialPipeline_LoadRejectsIncoherentEnvironment(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	t.Setenv("MATERIAL_PIPELINE_CHUNK_MIN_WORDS", "350")
	_, err := LoadMaterialPipeline(repoConfigDir)
	if !errors.Is(err, ErrInvalidMaterialPipeline) || !strings.Contains(err.Error(), "MATERIAL_PIPELINE_CHUNK_MIN_WORDS") {
		t.Fatalf("se esperaba el error con la variable, llegó %v", err)
	}
}

// El worker no arranca con una sección incoherente: Load devuelve el error.
func TestLoad_IncoherentMaterialPipelineStopsTheWorker(t *testing.T) {
	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")
	t.Setenv("MATERIAL_PIPELINE_CHUNK_MERGE_PERCENT", "80")

	_, err := Load()
	if !errors.Is(err, ErrInvalidMaterialPipeline) || !strings.Contains(err.Error(), "material_pipeline.chunk_merge_percent") {
		t.Fatalf("Load debía fallar nombrando chunk_merge_percent, llegó %v", err)
	}
	t.Logf("mensaje de arranque: %v", err)
}

// El worker carga la sección del fichero igual que el arnés.
func TestLoad_MaterialPipelineFromFile(t *testing.T) {
	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	harness, err := LoadMaterialPipeline()
	if err != nil {
		t.Fatalf("LoadMaterialPipeline: %v", err)
	}
	if got := cfg.GetMaterialPipelineConfigWithDefaults(); got != harness {
		t.Fatalf("el worker carga %+v y el arnés %+v", got, harness)
	}
	if cfg.MaterialPipeline.ChunkTargetWords != 300 || cfg.MaterialPipeline.ChunkMaxPercent != DefaultChunkMaxPercent {
		t.Fatalf("la sección no salió del fichero: %+v", cfg.MaterialPipeline)
	}
}

// Las imágenes de cada página (AR-PDF.4) quedan apagadas, a 100 dpi y con 10 s por página.
func TestMaterialPipeline_ImagesDefaults(t *testing.T) {
	r := resolveOK(t, MaterialPipelineConfig{})
	if r.ImagesEnabled || r.ImagesRenderDPI != 100 || r.ImagesPageTimeout != 10*time.Second {
		t.Fatalf("imágenes por defecto: enabled=%v dpi=%d timeout=%s", r.ImagesEnabled, r.ImagesRenderDPI, r.ImagesPageTimeout)
	}
	r = resolveOK(t, MaterialPipelineConfig{ImagesRenderDPI: 50, ImagesPageTimeout: time.Second})
	if r.ImagesRenderDPI != 50 || r.ImagesPageTimeout != time.Second {
		t.Fatalf("los extremos del rango son válidos: dpi=%d timeout=%s", r.ImagesRenderDPI, r.ImagesPageTimeout)
	}
}

func TestMaterialPipeline_ImagesFromEnvironment(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	t.Setenv("MATERIAL_PIPELINE_IMAGES_ENABLED", "true")
	t.Setenv("MATERIAL_PIPELINE_IMAGES_RENDER_DPI", "150")
	t.Setenv("MATERIAL_PIPELINE_IMAGES_PAGE_TIMEOUT", "3s")
	got, err := LoadMaterialPipeline(repoConfigDir)
	if err != nil {
		t.Fatalf("LoadMaterialPipeline: %v", err)
	}
	if !got.ImagesEnabled || got.ImagesRenderDPI != 150 || got.ImagesPageTimeout != 3*time.Second {
		t.Fatalf("imágenes con entorno: enabled=%v dpi=%d timeout=%s", got.ImagesEnabled, got.ImagesRenderDPI, got.ImagesPageTimeout)
	}
}

func TestMaterialPipeline_ImagesBadEnvironmentNamesTheVariable(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	t.Setenv("MATERIAL_PIPELINE_IMAGES_RENDER_DPI", "1200")
	_, err := LoadMaterialPipeline(repoConfigDir)
	if !errors.Is(err, ErrInvalidMaterialPipeline) || !strings.Contains(err.Error(), "MATERIAL_PIPELINE_IMAGES_RENDER_DPI") {
		t.Fatalf("se esperaba el error con la variable, llegó %v", err)
	}
	t.Logf("mensaje: %v", err)
}
