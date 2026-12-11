package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	sharedconfig "github.com/EduGoGroup/edugo-shared/config"
)

// Environment returns the active APP_ENV, defaulting to "local" when unset.
func Environment() string {
	if env := os.Getenv("APP_ENV"); env != "" {
		return env
	}
	return "local"
}

// DefaultConfigDirs son los directorios donde se busca config.yaml, en orden: el worker
// y el arnés corren desde la raíz del repo (./config).
var DefaultConfigDirs = []string{"./config", "../config"}

// materialPipelineBindings enlaza las claves de material_pipeline con sus variables de
// entorno. Lo comparten Load (el worker) y LoadMaterialPipeline (el arnés), para que las
// dos cargas no puedan divergir.
var materialPipelineBindings = map[string]string{
	// Carril de materiales (plan 043 F2): descarga + porcionado determinista. El máximo,
	// el mínimo y la fusión salen de sus porcentajes del objetivo (AR-PDF.1); las claves
	// en palabras los fijan a mano.
	"material_pipeline.download_max_bytes":          "MATERIAL_PIPELINE_DOWNLOAD_MAX_BYTES",
	"material_pipeline.chunk_target_words":          "MATERIAL_PIPELINE_CHUNK_TARGET_WORDS",
	"material_pipeline.chunk_max_percent":           "MATERIAL_PIPELINE_CHUNK_MAX_PERCENT",
	"material_pipeline.chunk_min_percent":           "MATERIAL_PIPELINE_CHUNK_MIN_PERCENT",
	"material_pipeline.chunk_merge_percent":         "MATERIAL_PIPELINE_CHUNK_MERGE_PERCENT",
	"material_pipeline.chunk_max_words":             "MATERIAL_PIPELINE_CHUNK_MAX_WORDS",
	"material_pipeline.chunk_min_words":             "MATERIAL_PIPELINE_CHUNK_MIN_WORDS",
	"material_pipeline.chunk_merge_threshold_words": "MATERIAL_PIPELINE_CHUNK_MERGE_THRESHOLD_WORDS",
	// Umbrales de dedupe (plan 044 D-044.2): coseno de embeddings; calibrados en F1b.
	"material_pipeline.dedupe_high": "MATERIAL_PIPELINE_DEDUPE_HIGH",
	"material_pipeline.dedupe_low":  "MATERIAL_PIPELINE_DEDUPE_LOW",
	// Reduce fase 2 (plan 044 D-044.3/D-044.4): umbral de relevancia, modo del paso
	// (local|api) y candado verbatim local_only.
	"material_pipeline.relevance_min":       "MATERIAL_PIPELINE_RELEVANCE_MIN",
	"material_pipeline.relevance_mode":      "MATERIAL_PIPELINE_RELEVANCE_MODE",
	"material_pipeline.verbatim_max_words":  "MATERIAL_PIPELINE_VERBATIM_MAX_WORDS",
	"material_pipeline.relevance_max_ideas": "MATERIAL_PIPELINE_RELEVANCE_MAX_IDEAS",
	// Selección final (plan 044 D-044.5): cupo de preguntas cuando el job no expone
	// target_questions por M2M.
	"material_pipeline.target_questions_default": "MATERIAL_PIPELINE_TARGET_QUESTIONS_DEFAULT",
	// Page images (AR-PDF.4): the switch, the render resolution and the per-page
	// timeout. Off by default.
	"material_pipeline.images_enabled":      "MATERIAL_PIPELINE_IMAGES_ENABLED",
	"material_pipeline.images_render_dpi":   "MATERIAL_PIPELINE_IMAGES_RENDER_DPI",
	"material_pipeline.images_page_timeout": "MATERIAL_PIPELINE_IMAGES_PAGE_TIMEOUT",
}

// LoadMaterialPipeline lee solo la sección material_pipeline como la lee el worker
// (config.yaml, la capa config-<APP_ENV>.yaml y el entorno), la resuelve y la valida, sin
// exigir el resto de la configuración del worker (secretos, hosts LLM). Es la carga del
// arnés de medida, para que lo medido sea lo desplegado. A diferencia de Load, que falte
// config.yaml es un error.
func LoadMaterialPipeline(dirs ...string) (MaterialPipelineConfig, error) {
	if len(dirs) == 0 {
		dirs = DefaultConfigDirs
	}
	dir, err := findConfigDir(dirs)
	if err != nil {
		return MaterialPipelineConfig{}, err
	}

	var holder struct {
		MaterialPipeline MaterialPipelineConfig `mapstructure:"material_pipeline"`
	}
	loader := sharedconfig.NewLoader(
		sharedconfig.WithEnvPrefix("EDUGO_WORKER"),
		sharedconfig.WithConfigPath(dir),
		sharedconfig.WithEnvironmentOverride(Environment()),
		sharedconfig.WithExplicitBindings(materialPipelineBindings),
	)
	if err := loader.Load(&holder); err != nil {
		return MaterialPipelineConfig{}, fmt.Errorf("error cargando material_pipeline de %s: %w", dir, err)
	}
	return holder.MaterialPipeline.Resolve()
}

// findConfigDir devuelve el primer directorio con un config.yaml. El loader compartido
// siempre busca en ./config antes que en las rutas dadas, así que aquí se busca igual:
// el directorio que se informa es el que el loader lee.
func findConfigDir(dirs []string) (string, error) {
	searched := dirs
	if len(dirs) == 0 || filepath.Clean(dirs[0]) != "config" {
		searched = append([]string{"./config"}, dirs...)
	}
	for _, d := range searched {
		if info, err := os.Stat(filepath.Join(d, "config.yaml")); err == nil && !info.IsDir() {
			return d, nil
		}
	}
	return "", fmt.Errorf("no se encontró config.yaml (se buscó en %s)", strings.Join(searched, ", "))
}

func Load() (*Config, error) {
	env := Environment()

	var cfg Config

	loader := sharedconfig.NewLoader(
		sharedconfig.WithEnvPrefix("EDUGO_WORKER"),
		sharedconfig.WithConfigPath("./config"),
		sharedconfig.WithConfigPath("../config"),
		sharedconfig.WithEnvironmentOverride(env),
		sharedconfig.WithDefaults(map[string]interface{}{
			"logging.version": "dev",
		}),
		sharedconfig.WithExplicitBindings(map[string]string{
			"messaging.rabbitmq.url": "RABBITMQ_URL",
			// M2M (plan 039 F4): service JWT + base URLs de dominio.
			"service_jwt.secret":    "SERVICE_JWT_SECRET",
			"api_academic.base_url": "API_ACADEMIC_BASE_URL",
			"api_learning.base_url": "API_LEARNING_BASE_URL",
			// Carril de materiales (plan 043 F3c): cola del riel material→evaluación. El
			// broker real es CloudAMQP (staging); este override permite fijar el nombre por
			// entorno sin tocar el YAML.
			"messaging.rabbitmq.queues.material_assessment_requested": "MATERIAL_ASSESSMENT_REQUESTED_QUEUE",
			// LLM (plan 039 D-039.3, AR-WORKER.5): hosts locales y credenciales API de EduGo.
			"llm.hosts.local.base_url":      "LLM_LOCAL_BASE_URL",
			"llm.hosts.local.max_in_flight": "LLM_LOCAL_MAX_IN_FLIGHT",
			"llm.hosts.local.keep_alive":    "LLM_LOCAL_KEEP_ALIVE",
			"llm.api.provider":              "LLM_API_PROVIDER",
			"llm.api.api_key":               "LLM_API_KEY",
			"llm.api.model":                 "LLM_API_MODEL",
			"llm.api.max_in_flight":         "LLM_API_MAX_IN_FLIGHT",
			// Re-suscripción de carriles RabbitMQ (AR-MINT.4).
			"messaging.rabbitmq.resubscribe.initial_delay": "RABBITMQ_RESUBSCRIBE_INITIAL_DELAY",
			"messaging.rabbitmq.resubscribe.max_delay":     "RABBITMQ_RESUBSCRIBE_MAX_DELAY",
			// Rescate de lo fallado en el carril de IA (HU-IA.6).
			"ai_rescue.enabled":                 "AI_RESCUE_ENABLED",
			"ai_rescue.sweep_interval":          "AI_RESCUE_SWEEP_INTERVAL",
			"ai_rescue.min_age":                 "AI_RESCUE_MIN_AGE",
			"ai_rescue.max_retries":             "AI_RESCUE_MAX_RETRIES",
			"ai_rescue.retry_backoff":           "AI_RESCUE_RETRY_BACKOFF",
			"ai_rescue.job_pending_stale_after": "AI_RESCUE_JOB_PENDING_STALE_AFTER",
		}),
		sharedconfig.WithExplicitBindings(materialPipelineBindings),
	)

	if err := loader.Load(&cfg); err != nil {
		return nil, fmt.Errorf("error loading worker config: %w", err)
	}

	if err := cfg.LLM.applyEnvHosts(os.Environ()); err != nil {
		return nil, err
	}

	// Derive logging.env from APP_ENV so logs are labeled with the correct environment
	if cfg.Logging.Env == "" {
		cfg.Logging.Env = env
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}
