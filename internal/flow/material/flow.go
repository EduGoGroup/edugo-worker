package material

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/assessmentimport"
	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline/reduce"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// Kind identifica el flujo material→evaluación dentro del motor de flujo.
const Kind flow.Kind = "material"

const materialLanguage = "es"

// Pasos del flujo material declarados en default.json.
const (
	StepSchoolSettings        flow.StepKind = "school_settings"
	StepTakeJob               flow.StepKind = "take_job"
	StepFetchPDF              flow.StepKind = "fetch_pdf"
	StepExtractChunks         flow.StepKind = "extract_chunks"
	StepSaveChunks            flow.StepKind = "save_chunks"
	StepNextChunk             flow.StepKind = "next_chunk"
	StepDigestChunk           flow.StepKind = "digest_chunk"
	StepProposeMultipleChoice flow.StepKind = "propose_multiple_choice"
	StepProposeMultipleSelect flow.StepKind = "propose_multiple_select"
	StepProposeTrueFalse      flow.StepKind = "propose_true_false"
	StepProposeShortAnswer    flow.StepKind = "propose_short_answer"
	StepProposeOpenEnded      flow.StepKind = "propose_open_ended"
	StepConsolidateCandidates flow.StepKind = "consolidate_candidates"
	StepVerifyCandidate       flow.StepKind = "verify_candidate"
	StepRecordChunk           flow.StepKind = "record_chunk"
	StepClosePhase1           flow.StepKind = "close_phase1"
	StepEmbed                 flow.StepKind = "embed"
	StepJudgePair             flow.StepKind = "judge_pair"
	StepScoreRelevance        flow.StepKind = "score_relevance"
	StepSelect                flow.StepKind = "select"
	StepDeliver               flow.StepKind = "deliver"
)

// Razones propias del flujo material que no derivan automáticamente de on_exhausted ni _service.
const (
	ReasonTypesMissedQuality  = flow.Reason("types_missed_quality")
	ReasonTypesMissedTime     = flow.Reason("types_missed_time")
	ReasonTypesMissedData     = flow.Reason("types_missed_data")
	ReasonTypesMissedUnknown  = flow.Reason("types_missed_unknown")
	ReasonTypesMissedMixed    = flow.Reason("types_missed_mixed")
	ReasonNoCandidatesQuality = flow.Reason("no_candidates_quality")
	ReasonNoCandidatesTime    = flow.Reason("no_candidates_time")
	ReasonNoCandidatesData    = flow.Reason("no_candidates_data")
	ReasonNoCandidatesUnknown = flow.Reason("no_candidates_unknown")
	ReasonNoCandidatesMixed   = flow.Reason("no_candidates_mixed")
	ReasonNoValidCandidates   = flow.Reason("no_valid_candidates")
	ReasonVerifierUnsupported = flow.Reason("verifier_unsupported")
	ReasonNoSelected          = flow.Reason("no_selected")
)

// ErrMalformedEvent marca un evento material.assessment_requested indecodificable o incompleto.
var ErrMalformedEvent = errors.New("evento material.assessment_requested malformado")

// ProposeStepKind devuelve el StepKind asociado a un question_type de «preguntar».
func ProposeStepKind(questionType string) (flow.StepKind, bool) {
	switch questionType {
	case assessmentimport.QuestionTypeMultipleChoice:
		return StepProposeMultipleChoice, true
	case assessmentimport.QuestionTypeMultipleSelect:
		return StepProposeMultipleSelect, true
	case assessmentimport.QuestionTypeTrueFalse:
		return StepProposeTrueFalse, true
	case assessmentimport.QuestionTypeShortAnswer:
		return StepProposeShortAnswer, true
	case assessmentimport.QuestionTypeOpenEnded:
		return StepProposeOpenEnded, true
	default:
		return "", false
	}
}

// Spec declara los 21 pasos y las razones específicas del flujo material.
func Spec() flow.Spec {
	return flow.Spec{
		Flow: Kind,
		Steps: []flow.StepKind{
			StepSchoolSettings, StepTakeJob, StepFetchPDF, StepExtractChunks, StepSaveChunks,
			StepNextChunk, StepDigestChunk, StepProposeMultipleChoice, StepProposeMultipleSelect,
			StepProposeTrueFalse, StepProposeShortAnswer, StepProposeOpenEnded, StepConsolidateCandidates,
			StepVerifyCandidate, StepRecordChunk, StepClosePhase1, StepEmbed, StepJudgePair,
			StepScoreRelevance, StepSelect, StepDeliver,
		},
		Reasons: []flow.Reason{
			ReasonTypesMissedQuality, ReasonTypesMissedTime, ReasonTypesMissedData,
			ReasonTypesMissedUnknown, ReasonTypesMissedMixed,
			ReasonNoCandidatesQuality, ReasonNoCandidatesTime, ReasonNoCandidatesData,
			ReasonNoCandidatesUnknown, ReasonNoCandidatesMixed,
			ReasonNoValidCandidates, ReasonVerifierUnsupported, ReasonNoSelected,
		},
	}
}

// NewObserver construye un observer del motor que registra eventos relevantes de cada intento.
func NewObserver(log logger.Logger) flow.Observer {
	return func(ev flow.TryEvent) {
		if log == nil {
			return
		}
		if ev.Cause == flow.CauseUnknown {
			log.Warn(flow.LogUnknownUncaught,
				"flow", string(ev.Flow), "step", string(ev.Step), "try", ev.Try, "error", ev.Err)
		}
	}
}

// Store abstrae las operaciones M2M sobre el cliente de learning para el carril de materiales.
type Store interface {
	GetJob(ctx context.Context, jobID string) (*m2m.PipelineJob, error)
	UpdateJobStatus(ctx context.Context, jobID, status string, phase int16, lastError *string) error
	ParkJob(ctx context.Context, jobID string, phase int16, reasonCode string) error
	FailJob(ctx context.Context, jobID string, phase int16, lastError string, reasonCode *string) error
	GetFileURL(ctx context.Context, jobID string) (*m2m.PresignedFile, error)
	SaveChunks(ctx context.Context, jobID string, chunks []m2m.ChunkInput) error
	GetNextPendingChunk(ctx context.Context, jobID string) (*m2m.NextChunk, error)
	SaveChunkArtifacts(ctx context.Context, chunkID string, summary *string, artifacts json.RawMessage, reasonCode *string, candidates []m2m.CandidatePayload) error
	MarkChunkFailed(ctx context.Context, chunkID, reason string, reasonCode *string) error
	ListCandidates(ctx context.Context, jobID string) ([]m2m.CandidateRecord, error)
	DeliverJob(ctx context.Context, jobID string, outcome, reasonCode *string) (string, int, error)
}

var _ Store = (*m2m.LearningPipelineClient)(nil)

// Provider abstrae las llamadas de generación LLM de fase 1 para el flujo material.
type Provider interface {
	DigestChunk(ctx context.Context, in llm.DigestChunkInput) (*llm.DigestChunkResult, error)
	ProposeQuestions(ctx context.Context, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error)
	VerifyCandidate(ctx context.Context, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error)
}

var _ Provider = (*ollama.Provider)(nil)

// DownloaderFunc descarga el archivo de una URL presignada respetando el límite de bytes.
type DownloaderFunc func(ctx context.Context, url string, maxBytes int64) ([]byte, error)

var _ DownloaderFunc = m2m.DownloadFile

var _ pdf.Extractor = (interface {
	Extract(context.Context, io.Reader) (string, error)
	ExtractWithMetadata(context.Context, io.Reader) (*pdf.ExtractionResult, error)
})(nil)

// ReducePasses agrupa las cuatro pasadas del reduce y el cupo de preguntas por defecto.
type ReducePasses struct {
	Dedupe                 *reduce.DedupePass
	Relevance              *reduce.RelevancePass
	Quality                *reduce.QualityPass
	Selection              *reduce.SelectionPass
	TargetQuestionsDefault int
}

// Config agrupa las dependencias necesarias para construir el flujo material.
type Config struct {
	Engine            *flow.Engine
	Settings          schoolsettings.Reader
	Store             Store
	Extractor         pdf.Extractor
	Download          DownloaderFunc
	Provider          Provider
	Reduce            ReducePasses
	ChunkConfig       chunking.Config
	DownloadMaxBytes  int64
	HeartbeatInterval time.Duration
	ParkTimeout       time.Duration
	SettingsCause     flow.Translator
	LearningCause     flow.Translator
	DownloadCause     flow.Translator
	PDFCause          flow.Translator
	GenerateCause     flow.Translator
	Running           *Running
	Logger            logger.Logger
}

// Flow ejecuta el carril material→evaluación gobernado por el motor de flujo.
type Flow struct {
	cfg Config
}

// New construye un Flow a partir de su configuración.
func New(cfg Config) *Flow {
	return &Flow{cfg: cfg}
}

// EventType devuelve el tipo de evento que consume este flujo.
func (f *Flow) EventType() string {
	return events.EventTypeMaterialAssessmentRequested
}

type noopLogger struct{}

func (noopLogger) Debug(string, ...any)      {}
func (noopLogger) Info(string, ...any)       {}
func (noopLogger) Warn(string, ...any)       {}
func (noopLogger) Error(string, ...any)      {}
func (noopLogger) Fatal(string, ...any)      {}
func (noopLogger) Sync() error               { return nil }
func (noopLogger) With(...any) logger.Logger { return noopLogger{} }

func (f *Flow) log() logger.Logger {
	if f.cfg.Logger == nil {
		return noopLogger{}
	}
	return f.cfg.Logger
}

func parseMaterialEvent(payload []byte) (events.MaterialAssessmentRequestedEvent, error) {
	var evt events.MaterialAssessmentRequestedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return evt, fmt.Errorf("%w: decode: %v", ErrMalformedEvent, err)
	}
	if evt.EventType != events.EventTypeMaterialAssessmentRequested {
		return evt, fmt.Errorf("%w: event_type=%q", ErrMalformedEvent, evt.EventType)
	}
	if evt.Payload.JobID == "" || evt.Payload.MaterialID == "" || evt.Payload.SchoolID == "" {
		return evt, fmt.Errorf("%w: identificadores vacíos", ErrMalformedEvent)
	}
	return evt, nil
}

// Process ejecuta el flujo completo para un evento material.assessment_requested.
// Solo devuelve error para eventos malformados (ErrMalformedEvent); cualquier otro
// desenlace queda persistido en el job y devuelve nil.
func (f *Flow) Process(ctx context.Context, payload []byte) error {
	evt, err := parseMaterialEvent(payload)
	if err != nil {
		return err
	}
	jobID := evt.Payload.JobID
	schoolID := evt.Payload.SchoolID

	if f.cfg.Running != nil && !f.cfg.Running.TryAcquire(jobID) {
		f.log().Info("job ya activo en este proceso, se omite entrega concurrente", "job_id", jobID)
		return nil
	}
	defer func() {
		if f.cfg.Running != nil {
			f.cfg.Running.Release(jobID)
		}
	}()

	settingsRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[string, m2m.SchoolSettings]{
		kind: StepSchoolSettings,
		run: func(stepCtx context.Context, sid string, _ flow.Attempt) flow.Result[m2m.SchoolSettings] {
			s, serr := f.cfg.Settings.GetSettings(stepCtx, sid)
			return flow.FromError(stepCtx, f.cfg.SettingsCause, s, serr)
		},
	}, schoolID)
	if settingsRes.Effect != flow.Proceed {
		f.settleFailure(ctx, nil, jobID, 0, settingsRes.Step, settingsRes.Effect, settingsRes.Reason, settingsRes.Err)
		return nil
	}
	if schoolsettings.ValueOr(settingsRes.Value, schoolsettings.KeyPipelineMode, schoolsettings.PipelineModeOff) != schoolsettings.PipelineModeOn {
		f.log().Info("carril material→evaluación apagado para la escuela; el job se cierra como failed",
			"job_id", jobID, "material_id", evt.Payload.MaterialID, "school_id", schoolID)
		f.failJob(ctx, nil, jobID, 0, jobReasonPipelineOff, nil)
		return nil
	}

	job, ok := f.readJobState(ctx, jobID)
	if !ok || job == nil || job.Status == "done" || job.Status == "failed" {
		return nil
	}

	if !f.takeJob(ctx, jobID, job.Phase) {
		return nil
	}
	hb := f.startHeartbeat(ctx, jobID)
	defer hb.Stop()

	degraded := job.Outcome != nil && *job.Outcome == m2m.JobOutcomeDegraded
	var degradedReason flow.Reason
	if degraded && job.ReasonCode != nil && !isTransientResumeReason(*job.ReasonCode) {
		degradedReason = flow.Reason(*job.ReasonCode)
	}

	if job.Phase < 1 || job.ChunkCounts["pending"] > 0 {
		if totalChunks(job.ChunkCounts) == 0 {
			if !f.runPhase0(ctx, hb, jobID) {
				return nil
			}
		} else {
			f.log().Info("job ya porcionado, la fase 0 no se repite", "job_id", jobID)
		}
		ok, p1Deg, p1Reason := f.runPhase1(ctx, hb, jobID)
		if !ok {
			return nil
		}
		if p1Deg {
			degraded = true
			if degradedReason == "" {
				degradedReason = p1Reason
			}
		}
		f.runPhase2(ctx, hb, jobID, stageDedupe, degraded, degradedReason)
		return nil
	}

	stage, ok := f.resolvePhase2Stage(ctx, hb, jobID, job.ReasonCode)
	if !ok {
		return nil
	}
	f.runPhase2(ctx, hb, jobID, stage, degraded, degradedReason)
	return nil
}

func (f *Flow) readJobState(ctx context.Context, jobID string) (*m2m.PipelineJob, bool) {
	job, err := f.cfg.Store.GetJob(ctx, jobID)
	if err == nil {
		return job, true
	}
	if ctx.Err() != nil {
		f.parkJob(ctx, nil, jobID, 0, string(flow.ReasonShutdown))
		return nil, false
	}
	cause := f.translateLearning(ctx, err)
	switch cause {
	case flow.CauseData:
		f.log().Warn("job inexistente o borrado (404), se omite", "job_id", jobID, "error", err.Error())
		return nil, false
	case flow.CauseService:
		f.parkJob(ctx, nil, jobID, 0, string(StepTakeJob)+"_service")
		return nil, false
	default:
		rc := "job_not_taken_" + string(cause)
		f.failJob(ctx, nil, jobID, 0, composeFailureMessage(StepTakeJob, flow.Reason(rc), err), &rc)
		return nil, false
	}
}

func (f *Flow) takeJob(ctx context.Context, jobID string, phase int16) bool {
	var conflict bool
	res := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[struct{}, struct{}]{
		kind: StepTakeJob,
		run: func(stepCtx context.Context, _ struct{}, _ flow.Attempt) flow.Result[struct{}] {
			err := f.cfg.Store.UpdateJobStatus(stepCtx, jobID, "processing", phase, nil)
			if errors.Is(err, m2m.ErrPipelineConflict) {
				conflict = true
				return flow.Pass(struct{}{})
			}
			return flow.FromError(stepCtx, f.cfg.LearningCause, struct{}{}, err)
		},
	}, struct{}{})
	if res.Effect != flow.Proceed {
		f.settleFailure(ctx, nil, jobID, phase, res.Step, res.Effect, res.Reason, res.Err)
		return false
	}
	return !conflict
}

func (f *Flow) translateLearning(ctx context.Context, err error) flow.Cause {
	if f.cfg.LearningCause == nil {
		return flow.CauseUnknown
	}
	return f.cfg.LearningCause.Cause(ctx, err)
}

func isTransientResumeReason(rc string) bool {
	return rc == "" || rc == string(flow.ReasonShutdown) || rc == string(flow.ReasonNoTimeLeft) ||
		rc == "stale_no_heartbeat" || strings.HasSuffix(rc, "_service")
}
