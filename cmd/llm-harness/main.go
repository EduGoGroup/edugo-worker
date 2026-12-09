// Command llm-harness es el entregable D-039.8 (extendido en 040 T2c y en la
// AR-INF.1): con el provider elegido por flag corre un modo y reporta lo medido y
// los tiempos:
//
//   - mode=generate (default, D-039.8): toma un material de muestra, corre
//     GenerateAssessment y valida el JSON contra las reglas del contrato 038.
//
//   - mode=review (040 T2c): corre ReviewAnswer contra una batería de casos de
//     muestra en español (correcto, incorrecto, parcial, vacío/sin sentido,
//     parafraseo, prompt-injection) y cuenta si verdict/score coinciden con lo
//     esperado.
//
//   - mode=embed (044 F1b): calibra el dedupe por embeddings. Vectoriza una batería
//     de pares dup/no_dup en español, calcula el coseno de cada par y reporta los
//     umbrales dup_high/dup_low, la zona gris y la separación por modelo candidato.
//
//   - mode=bank (AR-INF.1): pasa el banco etiquetado de learning por el carril de
//     corrección real (processor.ReviewAnswerLane) y saca una tabla por categoría.
//
//   - mode=material (AR-IA.3): pasa cada PDF de los casos por el procesador real del
//     riel material→evaluación, montado sobre un almacén en memoria, y cuenta la
//     generación, el sustento, la reducción, el borrador y el coste.
//
//   - mode=material-pairs (AR-IA.3): pasa parejas etiquetadas de preguntas por la
//     pasada de duplicadas real y cuenta, por categoría, qué escalón decide y qué.
//
// Sirve para (a) smoke de la infra LLM, (b) elegir el modelo local midiendo (no
// en papel) y (c) regresión de prompts.
//
// MIDE, NO JUZGA (ADR 0048): una corrida por caso, sin reintentos ni casos
// apartados; una salida vacía o inválida es un dato. No hay PASS/FAIL por lo que
// escribe el modelo y el código de salida solo es != 0 si el arnés no pudo correr
// (sin modelo, sin banco, sin poder guardar). Cada corrida se guarda como fichero
// nuevo en cmd/llm-harness/testdata/runs/ (runlog.go), sin pisar las anteriores.
//
// El modelo local sale del executor elegido en la política (o de -model para
// probar un modelo puntual conservando output_cap_tokens del executor).
//
// Uso:
//
//	go run ./cmd/llm-harness -mode generate -provider ollama -model qwen3:1.7b -questions 3
//	go run ./cmd/llm-harness -mode review   -provider ollama -model qwen3:1.7b
//	go run ./cmd/llm-harness -mode bank -executor gen_main \
//	    -bank ../edugo-api-learning/internal/core/domain/testdata/answer_bank.json \
//	    -deterministic /ruta/al/informe.json
//	go run ./cmd/llm-harness -mode generate -provider api -api-provider anthropic \
//	    -api-key "$LLM_API_KEY" -api-model claude-sonnet-5 -material ./material.txt
//
// Con el proveedor local, toda petición lleva keep_alive (-keep-alive, por defecto el
// del worker) y, solo con -warmup, el arnés pide a Ollama que cargue el modelo antes
// del primer caso: esa carga va a la cabecera (warmup), no a un caso (AR-MINT.3).
//
// NO instala nada ni asume que hay un Ollama corriendo: antes de medir comprueba que
// el servidor responde y que el modelo está instalado (nunca lo descarga); si no,
// termina con código != 0.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/assessmentimport"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	llmapi "github.com/EduGoGroup/edugo-worker/internal/llm/api"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
)

// sampleMaterial es el material por defecto si no se pasa -material.
const sampleMaterial = `La fotosíntesis es el proceso por el cual las plantas, algas y algunas
bacterias convierten la energía luminosa en energía química. Ocurre principalmente en los
cloroplastos, que contienen clorofila, el pigmento verde que absorbe la luz. En la fase
luminosa, la energía del sol se usa para dividir moléculas de agua (fotólisis), liberando
oxígeno. En la fase oscura (ciclo de Calvin), el dióxido de carbono se fija para formar
glucosa. La ecuación general es: 6 CO2 + 6 H2O + luz -> C6H12O6 + 6 O2.`

func main() {
	mode := flag.String("mode", "generate", "modo del harness: generate (contrato 038) | review (corrección, 040 T2c) | prep (preparación, 042 F2d) | review-prep (carril triturado short_answer, 042 F3d) | material (el riel material→evaluación entero, AR-IA.3) | material-pairs (parejas etiquetadas por la pasada de duplicadas, AR-IA.3) | embed (calibración dedupe por embeddings, 044 F1b) | relevance (calibración umbral relevancia, 044 F2a) | bank (banco etiquetado por el carril de corrección, AR-INF.1)")
	provider := flag.String("provider", "local", "provider LLM: local (alias de ollama) | ollama | api. 'local'/'api' espejan el vocabulario de la política por escuela (D-039.2; 'off' no aplica al harness)")
	materialPath := flag.String("material", "", "ruta a un archivo de texto con el material (vacío = muestra interna)")
	title := flag.String("title", "Fotosíntesis — capítulo 3", "título del material")
	subjectHint := flag.String("subject", "Biología", "pista de materia")
	numQuestions := flag.Int("questions", 3, "número de preguntas a generar")
	difficulty := flag.String("difficulty", "", "dificultad objetivo: easy|medium|hard (vacío = mezcla)")
	timeout := flag.Duration("timeout", 120*time.Second, "timeout de la generación")

	ollamaURL := flag.String("ollama-url", "http://localhost:11434", "base URL de Ollama")
	ollamaModel := flag.String("model", "", "modelo de Ollama (vacío = usa el modelo del executor resuelto; si se pasa, sobreescribe el modelo conservando output_cap_tokens)")
	executorFlag := flag.String("executor", "", "executor de generación de la política (vacío = el asignado al flujo del modo)")
	var hostFlags hostURLFlag
	flag.Var(&hostFlags, "host", "URL de un host de la política en formato nombre=URL (repetible)")
	keepAlive := flag.Duration("keep-alive", config.DefaultLocalKeepAlive, "keep_alive de cada petición a Ollama, como el del worker (AR-MINT.3; negativo = para siempre)")
	warmup := flag.Bool("warmup", false, "carga el modelo generador antes del primer caso; la carga va a la cabecera (AR-MINT.3)")

	apiProvider := flag.String("api-provider", "anthropic", "backend del provider api: anthropic|gemini")
	apiKey := flag.String("api-key", os.Getenv("LLM_API_KEY"), "API key (default env LLM_API_KEY)")
	apiModel := flag.String("api-model", "claude-sonnet-5", "modelo del provider api")
	apiBaseURL := flag.String("api-base-url", "", "base URL del provider api (vacío = default)")

	materialCasesPath := flag.String("material-cases", defaultMaterialCases, "modo material: fichero de casos (PDF y secciones declaradas)")
	materialInputsCSV := flag.String("material-inputs", "", "modo material: rutas coma-separadas a otros PDF, en lugar de los casos (sin secciones)")
	materialPairsPath := flag.String("material-pairs", defaultMaterialPairs, "modo material-pairs: fichero de parejas etiquetadas")
	embedModel := flag.String("embed-model", "", "modos material y material-pairs: modelo de embeddings (vacío = el del ejecutor embed de material en la política)")

	embedModelsCSV := flag.String("embed-models", "nomic-embed-text,embeddinggemma", "modo embed: modelos de embeddings coma-separados a comparar (secuencial)")
	embedPairsPath := flag.String("embed-pairs", defaultEmbedPairs, "modo embed: ruta a la batería de pares dup/no_dup")
	embedOutDir := flag.String("embed-out-dir", "", "modo embed: carpeta donde escribir results-<modelo>.json, sin pisar (vacío = una corrida nueva en -runs-dir)")

	relevanceCasesPath := flag.String("relevance-cases", defaultRelevanceCases, "modo relevance: ruta a la batería de casos central/peripheral/unanswerable")
	relevanceOutPath := flag.String("relevance-out", "", "modo relevance: ruta del resultado, sin pisar (vacío = una corrida nueva en -runs-dir)")

	bankPath := flag.String("bank", "", "modo bank: ruta al banco de learning (internal/core/domain/testdata/answer_bank.json)")
	deterministicPath := flag.String("deterministic", "", "modo bank: ruta al informe que escribe la prueba de learning con ANSWER_BANK_REPORT")
	runsDir := flag.String("runs-dir", defaultRunsDir, "carpeta del historial de corridas (un fichero nuevo por corrida, nunca se pisa)")
	policyEnv := flag.String("policy-env", "local", "ambiente de la política de inferencia (config/policy-<env>.json sobre el embebido)")

	flag.Parse()
	if err := checkRetiredEnv(); err != nil {
		fatalf("%v", err)
	}
	// 0 es el valor por defecto, como en el worker: el arnés nunca manda 0 (AR-MINT.3).
	if *keepAlive == 0 {
		*keepAlive = config.DefaultLocalKeepAlive
	}

	pol, polSrc, err := loadHarnessPolicy(*policyEnv, *timeout, nil)
	if err != nil {
		fatalf("política de inferencia inválida: %v", err)
	}

	// El modo embed no genera texto: usa el puerto Embedder (no LLMProvider), así que
	// no construye el provider LLM ni necesita material. Se resuelve y retorna aquí.
	if *mode == "embed" {
		runEmbed(*ollamaURL, *embedModelsCSV, *embedPairsPath, *embedOutDir, *runsDir, *timeout, polSrc)
		return
	}

	isLocal := *provider == "local" || *provider == "ollama"
	var resolved resolvedExecutors
	if isLocal {
		resolved, err = resolveHarnessExecutors(pol, *mode, *executorFlag, *ollamaModel, *embedModel, *ollamaURL, hostFlags)
		if err != nil {
			fatalf("resolviendo ejecutores: %v", err)
		}
	}

	// Los modos del riel de material comprueban sus datos ANTES de mirar si hay
	// modelo: un PDF que falta o una sección que no aparece paran el arnés aquí.
	var mat materialSetup
	if *mode == "material" || *mode == "material-pairs" {
		mat = prepareMaterialMode(*mode, *provider, *materialCasesPath, *materialInputsCSV, *materialPairsPath, resolved, *timeout)
	}

	content := sampleMaterial
	if *materialPath != "" {
		raw, err := os.ReadFile(*materialPath)
		if err != nil {
			fatalf("no se pudo leer el material %q: %v", *materialPath, err)
		}
		content = string(raw)
	}

	// La telemetría por llamada (AR-MINT.2, decisión 8): solo en bank y material.
	var calls *callRecorder
	if *mode == "bank" || *mode == "material" {
		var psURLs []string
		if isLocal {
			psURLs = resolved.psURLs()
		}
		calls = newCallRecorder(psURLs...)
	}

	p, err := buildProvider(*provider, providerFlags{
		onCall:      calls.observer(),
		keepAlive:   *keepAlive,
		outputCaps:  resolved.OutputCaps,
		loaded:      resolved.GenLoaded,
		ollamaURL:   resolved.GenURL,
		ollamaModel: resolved.Model,
		timeout:     *timeout,
		apiProvider: *apiProvider,
		apiKey:      *apiKey,
		apiModel:    *apiModel,
		apiBaseURL:  *apiBaseURL,
	})
	if err != nil {
		fatalf("construyendo provider: %v", err)
	}

	// Con el provider local, antes de medir se comprueba que Ollama responde y que
	// el modelo del executor resuelto (o -model) está instalado.
	modelName := *apiModel
	var mi modelInfo
	if *mode == "bank" && *provider == "api" && !flagSet("api-model") {
		// El banco no sale a una API externa con un modelo que nadie eligió.
		fatalf("el modo bank con -provider api pide -api-model dicho")
	}
	if isLocal {
		modelName = resolved.Model
		if strings.TrimSpace(modelName) == "" {
			fatalf("sin modelo: pasa -model o asigna un modelo al executor en la política")
		}
		mi, err = preflightOllama(resolved.GenURL, modelName, 15*time.Second)
		if err != nil {
			fatalf("comprobación previa: %v", err)
		}
	}
	info := newRunInfo(*mode, *provider, modelName, mi)
	info.Policy = &polSrc
	if isLocal {
		info.Executor = resolved.Executor
		info.Host = resolved.Host
		info.ModelOverride = resolved.ModelOverride
	}
	warmupHeader(&info, p, calls, *keepAlive, *warmup, *timeout)
	var deps railDeps
	if *mode == "material" || *mode == "material-pairs" {
		deps = mat.connect(p, &info, calls, *keepAlive)
	}

	switch *mode {
	case "generate":
		material := llm.MaterialInput{Title: *title, Content: content, SubjectHint: *subjectHint}
		params := llm.GenerationParams{NumQuestions: *numQuestions, Language: "es", Difficulty: *difficulty}
		runGenerate(p, info, *runsDir, material, params, len(content), *timeout)
	case "review":
		runReview(p, info, *runsDir, *timeout)
	case "prep":
		runPrep(p, info, *runsDir, *timeout)
	case "review-prep":
		runReviewPrep(p, info, *runsDir, *timeout)
	case "bank":
		runBank(p, info, *bankPath, *deterministicPath, *runsDir, *timeout, calls)
	case "material":
		runMaterial(deps, info, *runsDir, mat.cases, mat.casesSum, mat.params)
	case "material-pairs":
		runMaterialPairs(deps, info, *runsDir, mat.pairs, mat.pairsSum, mat.params)
	case "relevance":
		runRelevance(p, info, *runsDir, *relevanceCasesPath, *relevanceOutPath, *timeout)
	default:
		fatalf("modo desconocido %q (usa generate|review|prep|review-prep|material|material-pairs|embed|relevance|bank)", *mode)
	}
}

// materialSetup es lo que los modos material y material-pairs preparan antes de
// tocar el modelo: la configuración de producción y sus datos ya comprobados.
type materialSetup struct {
	cfg          config.MaterialPipelineConfig
	log          logger.Logger
	embedModel   string
	embedTimeout time.Duration
	embedURL     string
	embedLoaded  *ollama.LoadedModel
	params       materialParams
	cases        []preparedCase
	casesSum     string
	pairs        pairsFile
	pairsSum     string
}

// prepareMaterialMode lee la configuración de producción sin entorno y comprueba
// los datos del modo. Cualquier fallo aquí es del arnés: termina con código != 0.
func prepareMaterialMode(mode, provider, casesPath, inputsCSV, pairsPath string, resolved resolvedExecutors, timeout time.Duration) materialSetup {
	// La fase 1 y el juez de duplicadas van solo con el proveedor local (ADR 0036).
	if provider != "local" && provider != "ollama" {
		fatalf("el modo %s solo corre con el proveedor local (ADR 0036)", mode)
	}
	empty := &config.Config{}
	m := materialSetup{
		cfg:          empty.GetMaterialPipelineConfigWithDefaults(),
		log:          logger.NewSlogAdapter(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))),
		embedModel:   resolved.EmbedModel,
		embedTimeout: resolved.EmbedTimeout,
		embedURL:     resolved.EmbedURL,
		embedLoaded:  resolved.EmbedLoaded,
	}
	m.params = newMaterialParams(m.cfg, timeout, m.embedTimeout)

	if mode == "material-pairs" {
		var err error
		if m.pairs, m.pairsSum, err = loadMaterialPairs(pairsPath); err != nil {
			fatalf("%v", err)
		}
		return m
	}
	var cases []materialCase
	if strings.TrimSpace(inputsCSV) != "" {
		cases = casesFromInputs(inputsCSV)
	} else {
		var err error
		if cases, m.casesSum, err = loadMaterialCases(casesPath); err != nil {
			fatalf("%v", err)
		}
	}
	prepared, err := prepareMaterialCases(cases, chunkConfigFrom(m.cfg), m.log)
	if err != nil {
		fatalf("%v", err)
	}
	m.cases = prepared
	return m
}

// connect comprueba el modelo de embeddings (el generador ya se comprobó), lo deja
// en la cabecera de la corrida y arma las dependencias del riel.
func (m materialSetup) connect(p llm.LLMProvider, info *runInfo, calls *callRecorder, keepAlive time.Duration) railDeps {
	model, ok := p.(railModel)
	if !ok {
		fatalf("el proveedor %s no implementa las llamadas del riel de material", p.Name())
	}
	emi, err := preflightOllama(m.embedURL, m.embedModel, 15*time.Second)
	if err != nil {
		fatalf("comprobación previa del modelo de embeddings: %v", err)
	}
	info.EmbedModel = m.embedModel
	info.EmbedModelDigest = emi.Digest
	return railDeps{
		model: model,
		embedder: ollama.NewEmbedder(ollama.EmbedConfig{
			BaseURL:   m.embedURL,
			Model:     m.embedModel,
			Timeout:   m.embedTimeout,
			OnCall:    calls.observer(),
			KeepAlive: keepAlive,
			Loaded:    m.embedLoaded,
		}),
		cfg:   m.cfg,
		log:   m.log,
		calls: calls,
	}
}

// generateRun es lo que el modo generate guarda en el historial.
type generateRun struct {
	ElapsedMS     int64    `json:"elapsed_ms"`
	Error         string   `json:"error,omitempty"`
	JSONBytes     int      `json:"json_bytes"`
	ValidContract bool     `json:"valid_contract"`
	Issues        []string `json:"issues,omitempty"`
	Title         string   `json:"title,omitempty"`
	Questions     int      `json:"questions"`
	RequestedQ    int      `json:"requested_questions"`
}

// runGenerate corre el modo generación (D-039.8): genera una evaluación y la
// valida contra el contrato 038. Una generación fallida o que no cumple el
// contrato es un dato de la corrida, no un código de salida (ADR 0048).
func runGenerate(p llm.LLMProvider, info runInfo, runsDir string, material llm.MaterialInput, params llm.GenerationParams, contentBytes int, timeout time.Duration) {
	fmt.Printf("== llm-harness (generate) ==\n")
	fmt.Printf("provider : %s\n", p.Name())
	fmt.Printf("preguntas: %d\n", params.NumQuestions)
	fmt.Printf("material : %q (%d bytes)\n\n", material.Title, contentBytes)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	start := time.Now()
	rawJSON, genErr := p.GenerateAssessment(ctx, material, params)
	elapsed := time.Since(start)
	run := generateRun{ElapsedMS: elapsed.Milliseconds(), JSONBytes: len(rawJSON), RequestedQ: params.NumQuestions}

	fmt.Printf("generación: %s\n", elapsed.Round(time.Millisecond))
	if genErr != nil {
		fmt.Printf("resultado : la generación falló: %v\n", genErr)
		run.Error = genErr.Error()
		saveRun(runsDir, info, run)
		return
	}
	fmt.Printf("JSON      : %d bytes\n\n", len(rawJSON))

	contract, valErr := assessmentimport.Validate(rawJSON, assessmentimport.DefaultLimits())
	if valErr != nil {
		fmt.Printf("resultado : no cumple el contrato 038\n\n")
		if ve, ok := valErr.(*assessmentimport.ValidationError); ok {
			for _, iss := range ve.Issues {
				fmt.Printf("  - %s\n", iss.String())
				run.Issues = append(run.Issues, iss.String())
			}
		} else {
			fmt.Printf("  - %v\n", valErr)
			run.Issues = append(run.Issues, valErr.Error())
		}
		fmt.Printf("\n--- JSON recibido ---\n%s\n", prettyOrRaw(rawJSON))
		saveRun(runsDir, info, run)
		return
	}

	run.ValidContract = true
	run.Title = contract.Assessment.Title
	run.Questions = len(contract.Questions)
	fmt.Printf("resultado : cumple el contrato 038\n")
	fmt.Printf("  título          : %s\n", contract.Assessment.Title)
	fmt.Printf("  preguntas       : %d\n", len(contract.Questions))
	fmt.Printf("  tiempo total    : %s\n", elapsed.Round(time.Millisecond))
	saveRun(runsDir, info, run)
}

type providerFlags struct {
	// onCall es el registrador de la telemetría (nil fuera de bank y material); el
	// proveedor de pago no lo usa (AR-MINT.2).
	onCall llm.ModelCallObserver
	// keepAlive es el keep_alive de cada petición a Ollama (AR-MINT.3).
	keepAlive   time.Duration
	outputCaps  map[llm.CallKind]int
	loaded      *ollama.LoadedModel
	ollamaURL   string
	ollamaModel string
	timeout     time.Duration
	apiProvider string
	apiKey      string
	apiModel    string
	apiBaseURL  string
}

func buildProvider(kind string, f providerFlags) (llm.LLMProvider, error) {
	switch kind {
	// "local" es alias de "ollama": así el harness habla el mismo vocabulario que
	// la política por escuela (D-039.2: local|api|off). "off" no aplica al harness
	// (no hay generación que medir sin provider).
	case "local", "ollama":
		return ollama.New(ollama.Config{
			BaseURL:    f.ollamaURL,
			Model:      f.ollamaModel,
			Timeout:    f.timeout,
			OnCall:     f.onCall,
			KeepAlive:  f.keepAlive,
			OutputCaps: f.outputCaps,
			Loaded:     f.loaded,
		}), nil
	case "api":
		return llmapi.New(llmapi.Config{
			Provider: f.apiProvider,
			APIKey:   f.apiKey,
			Model:    f.apiModel,
			BaseURL:  f.apiBaseURL,
			Timeout:  f.timeout,
		})
	default:
		return nil, fmt.Errorf("provider desconocido %q (usa local|ollama|api)", kind)
	}
}

// warmupHeader deja keep_alive en la cabecera y, solo con -warmup, pide a Ollama que
// cargue el modelo generador antes del primer caso (AR-MINT.3, decisión 6). La carga va
// a la cabecera: su registro se saca del recorder para que no caiga en el primer caso.
// Un calentamiento fallido es un dato de la corrida, no un código de salida (ADR 0048).
// Con el proveedor de pago no hace nada.
func warmupHeader(info *runInfo, p llm.LLMProvider, calls *callRecorder, keepAlive time.Duration, enabled bool, timeout time.Duration) {
	op, ok := p.(*ollama.Provider)
	if !ok {
		return
	}
	info.KeepAlive = keepAlive.String()
	if !enabled {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	call, err := op.Warmup(ctx)
	_ = calls.take()
	w := &warmupRun{
		Status: call.Status, LoadDurationMS: call.LoadDuration.Milliseconds(),
		TotalDurationMS: call.TotalDuration.Milliseconds(), WallMS: call.Wall.Milliseconds(), DoneReason: call.DoneReason,
	}
	if err != nil {
		w.Error = err.Error()
		fmt.Printf("calentamiento: falló: %v\n", err)
	} else {
		fmt.Printf("calentamiento: modelo cargado en %d ms\n", w.LoadDurationMS)
	}
	info.Warmup = w
}

func prettyOrRaw(raw json.RawMessage) string {
	var buf []byte
	var tmp any
	if err := json.Unmarshal(raw, &tmp); err == nil {
		if b, err := json.MarshalIndent(tmp, "", "  "); err == nil {
			buf = b
		}
	}
	if buf == nil {
		return string(raw)
	}
	return string(buf)
}

// flagSet dice si un flag se pasó en la línea de comandos (no su valor por defecto).
func flagSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
