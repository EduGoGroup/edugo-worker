package main

// material_rail.go — mounts the production material->assessment flow
// (internal/flow/material) driven by *flow.Engine over the in-memory store
// (material_store.go). Replaces the legacy redelivery loop with the engine's
// park-and-resume cycle (ParkJob / resumeForSweep) up to maxResumes.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/bootstrap"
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
	"github.com/EduGoGroup/edugo-worker/internal/policy"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// maxRedeliveries preserves the historical queue-redelivery cap reported in params.max_redeliveries.
const maxRedeliveries = 3

// maxResumes caps how many rescue-sweep resumes after a service park the harness allows
// before marking the case as incomplete.
const maxResumes = 5

// Case outcomes.
const (
	outcomeComplete   = "complete"   // job reached done with a draft
	outcomeNoDraft    = "no_draft"   // ended without draft due to permanent failure or non-parked exit
	outcomeIncomplete = "incomplete" // exhausted service-park resumes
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

// passRun records one execution of a phase-2 pass, its report, error, and elapsed time.
// Resumes may produce more than one entry per pass.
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

// Spy wrappers around the four real reduce passes to capture their actual reports,
// errors, and timings directly without parsing logs.
type (
	dedupeProbe struct {
		inner *reduce.DedupePass
		log   passLog[reduce.DedupeReport]
	}
	relevanceProbe struct {
		inner *reduce.RelevancePass
		log   passLog[reduce.RelevanceReport]
	}
	qualityProbe struct {
		inner *reduce.QualityPass
		log   passLog[reduce.QualityReport]
	}
	selectionProbe struct {
		inner *reduce.SelectionPass
		log   passLog[reduce.SelectionReport]
	}
)

var (
	_ material.DedupeRunner    = (*dedupeProbe)(nil)
	_ material.RelevanceRunner = (*relevanceProbe)(nil)
	_ material.QualityRunner   = (*qualityProbe)(nil)
	_ material.SelectionRunner = (*selectionProbe)(nil)
)

func (d *dedupeProbe) Run(ctx context.Context, jobID string) (reduce.DedupeReport, error) {
	start := time.Now()
	rep, err := d.inner.Run(ctx, jobID)
	d.log.record(rep, err, start)
	return rep, err
}

func (r *relevanceProbe) Run(ctx context.Context, jobID string) (reduce.RelevanceReport, error) {
	start := time.Now()
	rep, err := r.inner.Run(ctx, jobID)
	r.log.record(rep, err, start)
	return rep, err
}

func (q *qualityProbe) Run(ctx context.Context, jobID string) (reduce.QualityReport, error) {
	start := time.Now()
	rep, err := q.inner.Run(ctx, jobID)
	q.log.record(rep, err, start)
	return rep, err
}

func (s *selectionProbe) Run(ctx context.Context, jobID string, target int) (reduce.SelectionReport, error) {
	start := time.Now()
	rep, err := s.inner.Run(ctx, jobID, target)
	s.log.record(rep, err, start)
	return rep, err
}

// railDeps holds external dependencies for mounting the rail: model, embedder,
// pipeline config, logger, and optional policy, host probes, and policy search dirs.
type railDeps struct {
	model      railModel
	embedder   llm.Embedder
	cfg        config.MaterialPipelineConfig
	log        logger.Logger
	calls      *callRecorder
	policy     *policy.Policy
	policyDirs []string
	probe      readiness.ProbeFunc
	embedProbe readiness.ProbeFunc
}

// processAttempt records one Process invocation (initial delivery or resume).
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

// runRail runs one PDF through the real material flow and returns the collected result.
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

	pol, err := resolveRailPolicy(deps)
	if err != nil {
		res.StartedAt = time.Now()
		res.EndedAt = res.StartedAt
		res.Outcome = outcomeNoDraft
		res.Attempts = []processAttempt{{Error: err.Error(), ErrorKind: errKindProvider, Permanent: true}}
		return res
	}
	baseObs := bootstrap.NewFlowObserver(deps.log)
	eng, err := flow.New(pol, bootstrap.FlowSpecs(), flow.WithObserver(func(ev flow.TryEvent) {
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

	causes, err := buildRailCauses(deps, pol, model)
	if err != nil {
		res.StartedAt = time.Now()
		res.EndedAt = res.StartedAt
		res.Outcome = outcomeNoDraft
		res.Attempts = []processAttempt{{Error: err.Error(), ErrorKind: errKindProvider, Permanent: true}}
		return res
	}
	genCause, embCause, m2mCause := causes.gen, causes.embed, causes.m2m

	extractor, err := pdf.NewExtractor(deps.log, deps.cfg.DownloadMaxBytes)
	if err != nil {
		res.StartedAt = time.Now()
		res.EndedAt = res.StartedAt
		res.Outcome = outcomeNoDraft
		res.Attempts = []processAttempt{{Error: err.Error(), ErrorKind: errKindProvider, Permanent: true}}
		return res
	}

	res.dedupe.inner = reduce.NewDedupePass(store, embedder, model, reduce.EngineConfig{
		Engine: eng, Flow: material.Kind, EmbedCause: embCause, JudgeCause: genCause,
	}, reduce.Config{DupHigh: deps.cfg.DedupeHigh, DupLow: deps.cfg.DedupeLow}, deps.log)
	res.relevance.inner = reduce.NewRelevancePass(store, model, nil, store, reduce.RelevanceEngine{
		Engine: eng, Flow: material.Kind, LocalCause: genCause, APICause: nil,
	}, reduce.RelevanceConfig{
		RelevanceMin:      deps.cfg.RelevanceMin,
		Mode:              deps.cfg.RelevanceMode,
		VerbatimMaxWords:  deps.cfg.VerbatimMaxWords,
		RelevanceMaxIdeas: deps.cfg.RelevanceMaxIdeas,
	}, deps.log)
	res.quality.inner = reduce.NewQualityPass(store, deps.log)
	res.selection.inner = reduce.NewSelectionPass(store, store, deps.log)

	matFlow := material.New(material.Config{
		Engine:           eng,
		Settings:         pipelineOnSettings{},
		Store:            store,
		Extractor:        extractor,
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
			Dedupe:                 res.dedupe,
			Relevance:              res.relevance,
			Quality:                res.quality,
			Selection:              res.selection,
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
		start := time.Now()
		err := matFlow.Process(ctx, payload)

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

// railCauses are the cause translators runRail hands to the material flow and its passes.
type railCauses struct {
	gen   *ollama.Translator
	embed *ollama.Translator
	m2m   flow.Translator
}

// buildRailCauses wires the generation translator to the generation host's probe and to
// the model's consecutive-timeout counter (limit from the policy host), and the embedding
// translator to the embedding host's probe.
func buildRailCauses(deps railDeps, pol policy.Policy, model *probeModel) (railCauses, error) {
	hosts, err := resolveRailHosts(deps, pol, "material")
	if err != nil {
		return railCauses{}, err
	}
	return railCauses{
		gen:   ollama.NewTranslator(hosts.genProbe, railTimeoutCounter(model, pol, hosts.genHost)),
		embed: ollama.NewTranslator(hosts.embedProbe, nil),
		m2m:   m2m.NewTranslator(),
	}, nil
}

func resolveRailPolicy(deps railDeps) (policy.Policy, error) {
	if deps.policy != nil {
		return *deps.policy, nil
	}
	policyEnv := "local"
	if f := flag.Lookup("policy-env"); f != nil && f.Value.String() != "" {
		policyEnv = f.Value.String()
	}
	var clientTimeout time.Duration
	if f := flag.Lookup("timeout"); f != nil {
		if d, err := time.ParseDuration(f.Value.String()); err == nil && d > 0 {
			clientTimeout = d
		}
	}
	loaded, _, err := loadHarnessPolicy(policyEnv, clientTimeout, deps.policyDirs)
	if err != nil {
		return policy.Policy{}, fmt.Errorf("loading harness policy (%s): %w", policyEnv, err)
	}
	return loaded, nil
}

type consecutiveTimeoutReader interface {
	TimedOutInARow() int
}

// policyTimeoutCounter pairs a provider's consecutive-timeout counter with the
// timeouts_to_service threshold declared on its policy host.
type policyTimeoutCounter struct {
	inner consecutiveTimeoutReader
	limit int
}

func (c policyTimeoutCounter) TimedOutInARow() int    { return c.inner.TimedOutInARow() }
func (c policyTimeoutCounter) TimeoutsToService() int { return c.limit }

func railTimeoutCounter(source any, pol policy.Policy, hostName string) ollama.TimeoutCounter {
	reader, ok := source.(consecutiveTimeoutReader)
	if !ok {
		return nil
	}
	if tc, ok := source.(ollama.TimeoutCounter); ok && tc.TimeoutsToService() > 0 {
		return tc
	}
	if h, ok := policyHostByName(pol, hostName); ok && h.TimeoutsToService > 0 {
		return policyTimeoutCounter{inner: reader, limit: h.TimeoutsToService}
	}
	if tc, ok := source.(ollama.TimeoutCounter); ok {
		return tc
	}
	return policyTimeoutCounter{inner: reader}
}

func policyHostByName(pol policy.Policy, name string) (policy.Host, bool) {
	for _, h := range pol.Hosts() {
		if h.Name == name {
			return h, true
		}
	}
	return policy.Host{}, false
}

func hostVersionProbe(pol policy.Policy, hostName, baseURL string) readiness.ProbeFunc {
	h, ok := policyHostByName(pol, hostName)
	if !ok || !h.Probe.Enabled || strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return readiness.NewVersionProbe([]string{baseURL}, h.Probe.Timeout)
}

type railRuntimeHosts struct {
	genHost    string
	genProbe   readiness.ProbeFunc
	embedProbe readiness.ProbeFunc
}

// resolveRailHosts resolves the generation host name and per-host readiness probes
// from railDeps overrides, CLI flags, or the call recorder without modifying main.go.
// It fails when a host URL is known but the policy executors cannot be resolved against it,
// instead of leaving the host probes nil.
func resolveRailHosts(deps railDeps, pol policy.Policy, mode string) (railRuntimeHosts, error) {
	out := railRuntimeHosts{
		genProbe:   deps.probe,
		embedProbe: deps.embedProbe,
	}

	var executorFlag, ollamaURL string
	var hosts map[string]string
	if f := flag.Lookup("executor"); f != nil {
		executorFlag = f.Value.String()
	}
	if f := flag.Lookup("ollama-url"); f != nil {
		ollamaURL = f.Value.String()
	}
	if f := flag.Lookup("host"); f != nil {
		if hf, ok := f.Value.(*hostURLFlag); ok && hf != nil && len(*hf) > 0 {
			hosts = *hf
		}
	}
	if ollamaURL == "" && deps.calls != nil && len(deps.calls.psURLs) > 0 {
		ollamaURL = deps.calls.psURLs[0]
	}

	if genExec, err := resolveHarnessExecutor(pol, mode, executorFlag); err == nil {
		out.genHost = genExec.Host
	}
	if ollamaURL == "" && len(hosts) == 0 {
		return out, nil
	}

	resolved, err := resolveHarnessExecutors(pol, mode, executorFlag, "", "", ollamaURL, hosts)
	if err != nil {
		return out, fmt.Errorf("resolving rail hosts (%s): %w", mode, err)
	}
	out.genHost = resolved.Host
	if out.genProbe == nil {
		out.genProbe = hostVersionProbe(pol, resolved.Host, resolved.GenURL)
	}
	if out.embedProbe == nil {
		if embExec, ok := pol.Assigned("material", policy.ClassEmbed); ok {
			out.embedProbe = hostVersionProbe(pol, embExec.Host, resolved.EmbedURL)
		}
	}
	return out, nil
}
