package main

// material_rail.go — monta el flujo de PRODUCCIÓN del riel material→evaluación
// (internal/flow/material) gobernado por *flow.Engine sobre el almacén en memoria
// (material_store.go). Reemplaza la antigua bucle de reentregas por el ciclo de
// aparcado y reanudación del motor (ParkJob / resumeForSweep) hasta maxResumes.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/llm/readiness"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// maxResumes es cuántas reanudaciones por aparcado de servicio permite el arnés antes
// de marcar el caso como incompleto.
const maxResumes = 5

// maxRedeliveries conserva el nombre esperado por materialParams en material.go.
const maxRedeliveries = maxResumes

// Desenlaces de un caso.
const (
	outcomeComplete   = "complete"   // el job quedó done con borrador
	outcomeNoDraft    = "no_draft"   // terminó sin borrador por fallo permanente o sin error transitorio
	outcomeIncomplete = "incomplete" // se agotaron las reanudaciones tras aparcar por servicio
)

// chunkConfigFrom arma la configuración del troceo desde la del riel.
func chunkConfigFrom(mp config.MaterialPipelineConfig) chunking.Config {
	return chunking.Config{
		TargetWords:         mp.ChunkTargetWords,
		MaxWords:            mp.ChunkMaxWords,
		MinWords:            mp.ChunkMinWords,
		MergeThresholdWords: mp.ChunkMergeThresholdWords,
	}
}

// pipelineOnSettings es la política de una escuela con el riel encendido.
type pipelineOnSettings struct{}

func (pipelineOnSettings) GetSettings(_ context.Context, schoolID string) (m2m.SchoolSettings, error) {
	return m2m.SchoolSettings{
		SchoolID: schoolID,
		Settings: []m2m.ResolvedSetting{{Key: schoolsettings.KeyPipelineMode, Value: schoolsettings.PipelineModeOn, Source: "school"}},
	}, nil
}

// localFileDownload hace de descarga: la «URL» es una ruta del disco.
func localFileDownload(_ context.Context, url string, maxBytes int64) ([]byte, error) {
	data, err := os.ReadFile(url)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: %d bytes", pdf.ErrPDFTooLarge, len(data))
	}
	return data, nil
}

// passRun es una ejecución de una pasada de la fase 2: su informe, su error y lo que
// tardó. Con reanudaciones puede haber más de una por pasada.
type passRun[R any] struct {
	Report    R      `json:"report"`
	Error     string `json:"error,omitempty"`
	ErrorKind string `json:"error_kind,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
}

// passLog guarda las ejecuciones de una pasada.
type passLog[R any] struct{ runs []passRun[R] }

func (l *passLog[R]) record(report R, err error, start time.Time) {
	run := passRun[R]{Report: report, ElapsedMS: time.Since(start).Milliseconds()}
	if err != nil {
		run.Error = err.Error()
		run.ErrorKind = classifyModelError(err)
	}
	l.runs = append(l.runs, run)
}

func (l *passLog[R]) firstOK() (R, bool) {
	for _, r := range l.runs {
		if r.Error == "" {
			return r.Report, true
		}
	}
	var zero R
	return zero, false
}

func (l *passLog[R]) elapsedMS() int64 {
	var total int64
	for _, r := range l.runs {
		total += r.ElapsedMS
	}
	return total
}

type (
	dedupeProbe    struct{ log passLog[reduce.DedupeReport] }
	relevanceProbe struct {
		log passLog[reduce.RelevanceReport]
	}
	qualityProbe   struct{ log passLog[reduce.QualityReport] }
	selectionProbe struct {
		log passLog[reduce.SelectionReport]
	}
)

// railDeps es lo que el montaje recibe de fuera: el modelo, el embedder, la
// configuración del riel y el logger; opcionalmente política y sonda de disponibilidad.
type railDeps struct {
	model    railModel
	embedder llm.Embedder
	cfg      config.MaterialPipelineConfig
	log      logger.Logger
	calls    *callRecorder
	policy   *policy.Policy
	probe    readiness.ProbeFunc
}

// processAttempt es una llamada a Process (la entrega inicial o una reanudación).
type processAttempt struct {
	ElapsedMS  int64  `json:"elapsed_ms"`
	Error      string `json:"error,omitempty"`
	ErrorKind  string `json:"error_kind,omitempty"`
	Permanent  bool   `json:"permanent,omitempty"`
	Parked     bool   `json:"parked,omitempty"`
	WaitingOn  string `json:"waiting_on,omitempty"`
	ReasonCode string `json:"reason_code,omitempty"`
}

// railResult es todo lo que deja la corrida de un caso por el riel.
type railResult struct {
	Outcome   string
	Attempts  []processAttempt
	StartedAt time.Time
	EndedAt   time.Time

	store     *memoryStore
	model     *probeModel
	embedder  *probeEmbedder
	dedupe    *dedupeProbe
	relevance *relevanceProbe
	quality   *qualityProbe
	selection *selectionProbe
	tries     []flow.TryEvent
}

// runRail pasa UN PDF por el flujo material real y devuelve lo que quedó.
func runRail(ctx context.Context, deps railDeps, jobID, pdfPath string) *railResult {
	store := newMemoryStore(jobID, pdfPath)
	model := newProbeModel(deps.model)
	embedder := &probeEmbedder{inner: deps.embedder}
	tryCol := &flowTryCollector{}

	res := &railResult{
		store:     store,
		model:     model,
		embedder:  embedder,
		dedupe:    &dedupeProbe{},
		relevance: &relevanceProbe{},
		quality:   &qualityProbe{},
		selection: &selectionProbe{},
	}

	pol := resolveRailPolicy(deps)
	baseObs := material.NewObserver(deps.log)
	eng, err := flow.New(pol, []flow.Spec{material.Spec()}, flow.WithObserver(func(ev flow.TryEvent) {
		tryCol.record(ev)
		baseObs(ev)
	}))
	if err != nil {
		res.StartedAt = time.Now()
		res.EndedAt = res.StartedAt
		res.Outcome = outcomeNoDraft
		res.Attempts = []processAttempt{{Error: err.Error(), ErrorKind: errKindProvider, Permanent: true}}
		return res
	}

	genCause := ollama.NewTranslator(deps.probe, model)
	m2mCause := m2m.NewTranslator()
	tracker := newRailPassTracker(store, res, tryCol, deps.cfg, deps.log)

	matFlow := material.New(material.Config{
		Engine:           eng,
		Settings:         pipelineOnSettings{},
		Store:            store,
		Extractor:        pdf.NewExtractor(deps.log),
		Download:         localFileDownload,
		Provider:         model,
		ChunkConfig:      chunkConfigFrom(deps.cfg),
		DownloadMaxBytes: deps.cfg.DownloadMaxBytes,
		ParkTimeout:      5 * time.Second,
		SettingsCause:    m2mCause,
		LearningCause:    m2mCause,
		DownloadCause:    m2m.NewDownloadTranslator(),
		PDFCause:         pdf.NewTranslator(),
		GenerateCause:    genCause,
		Running:          material.NewRunning(),
		Logger:           deps.log,
		Reduce: material.ReducePasses{
			Dedupe: reduce.NewDedupePass(tracker.storeFor("dedupe"), embedder, model, reduce.EngineConfig{
				Engine: eng, Flow: material.Kind, EmbedCause: genCause, JudgeCause: genCause,
			}, reduce.Config{DupHigh: deps.cfg.DedupeHigh, DupLow: deps.cfg.DedupeLow}, tracker.logFor("dedupe")),
			Relevance: reduce.NewRelevancePass(tracker.storeFor("relevance"), model, nil, store, reduce.RelevanceEngine{
				Engine: eng, Flow: material.Kind, LocalCause: genCause, APICause: genCause,
			}, reduce.RelevanceConfig{
				RelevanceMin:      deps.cfg.RelevanceMin,
				Mode:              deps.cfg.RelevanceMode,
				VerbatimMaxWords:  deps.cfg.VerbatimMaxWords,
				RelevanceMaxIdeas: deps.cfg.RelevanceMaxIdeas,
			}, tracker.logFor("relevance")),
			Quality:                reduce.NewQualityPass(tracker.storeFor("quality"), tracker.logFor("quality")),
			Selection:              reduce.NewSelectionPass(tracker.storeFor("selection"), store, tracker.logFor("selection")),
			TargetQuestionsDefault: deps.cfg.TargetQuestionsDefault,
		},
	})

	payload, _ := json.Marshal(events.MaterialAssessmentRequestedEvent{
		EventID:      "harness-" + jobID,
		EventType:    events.EventTypeMaterialAssessmentRequested,
		EventVersion: "1.0",
		Timestamp:    time.Now().UTC(),
		Payload: events.MaterialAssessmentRequestedPayload{
			JobID:      jobID,
			MaterialID: "material-" + jobID,
			SchoolID:   "school-harness",
		},
	})

	res.StartedAt = time.Now()
	res.Outcome = outcomeIncomplete
	for attempt := 0; attempt <= maxResumes; attempt++ {
		tracker.beginAttempt()
		start := time.Now()
		err := matFlow.Process(ctx, payload)
		tracker.endAttempt(ctx)

		jobSnap, _ := store.GetJob(ctx, jobID)
		a := processAttempt{
			ElapsedMS: time.Since(start).Milliseconds(),
			Parked:    store.parked(),
		}
		if err != nil {
			a.Error = err.Error()
			a.ErrorKind = classifyModelError(err)
			a.Permanent = errors.Is(err, material.ErrMalformedEvent)
		}
		if jobSnap != nil {
			if jobSnap.WaitingOn != nil {
				a.WaitingOn = *jobSnap.WaitingOn
			}
			if jobSnap.ReasonCode != nil {
				a.ReasonCode = *jobSnap.ReasonCode
			}
		}
		res.Attempts = append(res.Attempts, a)

		if store.delivered() {
			res.Outcome = outcomeComplete
			break
		}
		if store.failed() || err != nil {
			res.Outcome = outcomeNoDraft
			break
		}
		if store.parked() {
			if attempt < maxResumes {
				store.resumeForSweep()
				continue
			}
			res.Outcome = outcomeIncomplete
			break
		}
		res.Outcome = outcomeNoDraft
		break
	}
	res.EndedAt = time.Now()
	res.tries = tryCol.snapshot()
	return res
}

func resolveRailPolicy(deps railDeps) policy.Policy {
	if deps.policy != nil {
		return *deps.policy
	}
	policyEnv := "local"
	if f := flag.Lookup("policy-env"); f != nil && f.Value.String() != "" {
		policyEnv = f.Value.String()
	}
	if loaded, _, err := loadHarnessPolicy(policyEnv, 0, nil); err == nil {
		return loaded
	}
	return policy.Default()
}

// railPassTracker observa el inicio y el informe final de cada pasada del reduce sin
// alterar el contrato concreto de material.ReducePasses.
type railPassTracker struct {
	store  *memoryStore
	res    *railResult
	tryCol *flowTryCollector
	cfg    config.MaterialPipelineConfig
	base   logger.Logger

	activePass   string
	startedAt    time.Time
	before       []m2m.CandidateRecord
	tryStartIdx  int
	recordedPass map[string]bool
}

func newRailPassTracker(store *memoryStore, res *railResult, tryCol *flowTryCollector, cfg config.MaterialPipelineConfig, base logger.Logger) *railPassTracker {
	return &railPassTracker{store: store, res: res, tryCol: tryCol, cfg: cfg, base: base}
}

func (t *railPassTracker) beginAttempt() {
	t.activePass = ""
	t.before = nil
	t.recordedPass = map[string]bool{}
}

func (t *railPassTracker) endAttempt(ctx context.Context) {
	if t.activePass != "" && !t.recordedPass[t.activePass] {
		t.finalizeOpenPass(ctx)
	}
}

func (t *railPassTracker) onListCandidates(ctx context.Context, pass, jobID string) {
	if t.activePass != "" && t.activePass != pass && !t.recordedPass[t.activePass] {
		t.finalizeOpenPass(ctx)
	}
	if t.activePass != pass {
		t.activePass = pass
		t.startedAt = time.Now()
		t.tryStartIdx = len(t.tryCol.snapshot())
		t.before, _ = t.store.ListCandidates(ctx, jobID)
	}
}

func (t *railPassTracker) finalizeOpenPass(ctx context.Context) {
	pass := t.activePass
	t.recordedPass[pass] = true
	evErr := t.lastAttemptError()
	if pass == "dedupe" && evErr == nil {
		// DedupePass retorna temprano sin loguear cuando hay menos de 2 candidatas vivas.
		live := countLiveValidCandidates(t.before)
		t.res.dedupe.log.record(reduce.DedupeReport{Candidates: len(t.before), Processed: live}, nil, t.startedAt)
		return
	}
	if evErr == nil {
		evErr = fmt.Errorf("pasada %s interrumpida", pass)
	}
	switch pass {
	case "dedupe":
		t.res.dedupe.log.record(reduce.DedupeReport{Candidates: len(t.before)}, evErr, t.startedAt)
	case "relevance":
		t.res.relevance.log.record(reduce.RelevanceReport{Candidates: len(t.before)}, evErr, t.startedAt)
	case "quality":
		t.res.quality.log.record(reduce.QualityReport{Candidates: len(t.before)}, evErr, t.startedAt)
	case "selection":
		t.res.selection.log.record(reduce.SelectionReport{}, evErr, t.startedAt)
	}
	_ = ctx
}

func countLiveValidCandidates(records []m2m.CandidateRecord) int {
	n := 0
	for _, r := range records {
		if r.Status != candStatusCandidate {
			continue
		}
		if p, err := materialpipeline.ValidateCandidatePayload(r.Payload); err == nil && p != nil {
			n++
		}
	}
	return n
}

func (t *railPassTracker) lastAttemptError() error {
	events := t.tryCol.snapshot()
	var last error
	for i := t.tryStartIdx; i < len(events); i++ {
		if events[i].Outcome != flow.Passed && events[i].Err != nil {
			last = events[i].Err
		}
	}
	return last
}

func (t *railPassTracker) storeFor(pass string) *railPassStore {
	return &railPassStore{tracker: t, pass: pass, inner: t.store}
}

func (t *railPassTracker) logFor(pass string) logger.Logger {
	return &railPassLogger{tracker: t, pass: pass, inner: t.base}
}

type railPassStore struct {
	tracker *railPassTracker
	pass    string
	inner   *memoryStore
}

func (s *railPassStore) ListCandidates(ctx context.Context, jobID string) ([]m2m.CandidateRecord, error) {
	s.tracker.onListCandidates(ctx, s.pass, jobID)
	return s.inner.ListCandidates(ctx, jobID)
}

func (s *railPassStore) UpdateCandidates(ctx context.Context, updates []m2m.CandidateUpdate) (int, error) {
	return s.inner.UpdateCandidates(ctx, updates)
}

func (s *railPassStore) GetJobIdeas(ctx context.Context, jobID string) ([]string, error) {
	return s.inner.GetJobIdeas(ctx, jobID)
}

type railPassLogger struct {
	tracker *railPassTracker
	pass    string
	inner   logger.Logger
}

func (l *railPassLogger) Debug(msg string, kvs ...any) { l.inner.Debug(msg, kvs...) }
func (l *railPassLogger) Warn(msg string, kvs ...any)  { l.inner.Warn(msg, kvs...) }
func (l *railPassLogger) Error(msg string, kvs ...any) { l.inner.Error(msg, kvs...) }
func (l *railPassLogger) Fatal(msg string, kvs ...any) { l.inner.Fatal(msg, kvs...) }
func (l *railPassLogger) Sync() error                  { return l.inner.Sync() }
func (l *railPassLogger) With(...any) logger.Logger    { return l }

func (l *railPassLogger) Info(msg string, kvs ...any) {
	l.inner.Info(msg, kvs...)
	f := kvToMap(kvs...)
	t := l.tracker
	switch {
	case l.pass == "dedupe" && msg == "pasada 1 de dedupe completa":
		after, _ := t.store.ListCandidates(context.Background(), t.store.job.JobID)
		pText, pEmbed := countDedupeTextEmbedPairs(context.Background(), t.before, after, t.cfg.DedupeHigh, t.cfg.DedupeLow)
		pLLM, _ := l.countJudgeOutcomes()
		t.res.dedupe.log.record(reduce.DedupeReport{
			Candidates:         kvInt(f, "candidatas"),
			Processed:          kvInt(f, "procesadas"),
			Clusters:           kvInt(f, "grupos"),
			DroppedDup:         kvInt(f, "dropped_dup"),
			EmbeddingsComputed: kvInt(f, "embeddings_nuevos"),
			LLMCalls:           kvInt(f, "llm_calls"),
			PairsText:          pText,
			PairsEmbed:         pEmbed,
			PairsLLM:           pLLM,
			PairsUndecided:     kvInt(f, "pares_sin_decidir"),
		}, nil, t.startedAt)
		t.recordedPass["dedupe"] = true
	case l.pass == "relevance" && msg == "pasada 2 de relevancia completa":
		t.res.relevance.log.record(reduce.RelevanceReport{
			Candidates:        kvInt(f, "candidatas"),
			Processed:         kvInt(f, "procesadas"),
			Scored:            kvInt(f, "puntuadas"),
			DroppedIrrelevant: kvInt(f, "dropped_irrelevant"),
			Unscored:          kvInt(f, "sin_score"),
			LocalForced:       kvInt(f, "local_forzado"),
			LLMCalls:          kvInt(f, "llm_calls"),
			IdeasFromSource:   true,
		}, nil, t.startedAt)
		t.recordedPass["relevance"] = true
	case l.pass == "quality" && msg == "pasada 3 de calidad completa":
		t.res.quality.log.record(reduce.QualityReport{
			Candidates:     kvInt(f, "candidatas"),
			Processed:      kvInt(f, "procesadas"),
			Valid:          kvInt(f, "validas"),
			DroppedInvalid: kvInt(f, "dropped_invalid"),
		}, nil, t.startedAt)
		t.recordedPass["quality"] = true
	case l.pass == "selection" && msg == "pasada 4 de selección final completa":
		uncov := make([]string, kvInt(f, "ideas_sin_cubrir"))
		t.res.selection.log.record(reduce.SelectionReport{
			CandidatasVivas: kvInt(f, "vivas"),
			Selected:        kvInt(f, "seleccionadas"),
			TargetQuestions: kvInt(f, "target"),
			IdeasCubiertas:  kvInt(f, "ideas_cubiertas"),
			IdeasSinCubrir:  uncov,
		}, nil, t.startedAt)
		t.recordedPass["selection"] = true
	case l.pass == "selection" && msg == "selección final: el job ya tenía ≥target seleccionadas, no se re-selecciona":
		t.res.selection.log.record(reduce.SelectionReport{
			Selected:        kvInt(f, "ya_seleccionadas"),
			TargetQuestions: kvInt(f, "target"),
			AlreadySelected: true,
		}, nil, t.startedAt)
		t.recordedPass["selection"] = true
	}
}

func (l *railPassLogger) countJudgeOutcomes() (llmPairs, undecidedPairs int) {
	events := l.tracker.tryCol.snapshot()
	for i := l.tracker.tryStartIdx; i < len(events); i++ {
		ev := events[i]
		if ev.Step != material.StepJudgePair {
			continue
		}
		if ev.Outcome == flow.Passed {
			llmPairs++
		}
	}
	// pares_sin_decidir viene en el log de dedupe cuando la pasada agotó los reintentos.
	return llmPairs, 0
}

func kvToMap(kvs ...any) map[string]int {
	out := make(map[string]int, len(kvs)/2)
	for i := 0; i+1 < len(kvs); i += 2 {
		key, ok := kvs[i].(string)
		if !ok {
			continue
		}
		if val, ok := kvs[i+1].(int); ok {
			out[key] = val
		}
	}
	return out
}

func kvInt(m map[string]int, key string) int { return m[key] }
