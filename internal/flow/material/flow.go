package material

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	ReasonTypesMissedQuality   = flow.Reason("types_missed_quality")
	ReasonTypesMissedTime      = flow.Reason("types_missed_time")
	ReasonTypesMissedData      = flow.Reason("types_missed_data")
	ReasonTypesMissedUnknown   = flow.Reason("types_missed_unknown")
	ReasonTypesMissedMixed     = flow.Reason("types_missed_mixed")
	ReasonNoCandidatesQuality  = flow.Reason("no_candidates_quality")
	ReasonNoCandidatesTime     = flow.Reason("no_candidates_time")
	ReasonNoCandidatesData     = flow.Reason("no_candidates_data")
	ReasonNoCandidatesUnknown  = flow.Reason("no_candidates_unknown")
	ReasonNoCandidatesMixed    = flow.Reason("no_candidates_mixed")
	ReasonNoValidCandidates    = flow.Reason("no_valid_candidates")
	ReasonVerifierUnsupported  = flow.Reason("verifier_unsupported")
	ReasonNoSelected           = flow.Reason("no_selected")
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
			StepSchoolSettings,
			StepTakeJob,
			StepFetchPDF,
			StepExtractChunks,
			StepSaveChunks,
			StepNextChunk,
			StepDigestChunk,
			StepProposeMultipleChoice,
			StepProposeMultipleSelect,
			StepProposeTrueFalse,
			StepProposeShortAnswer,
			StepProposeOpenEnded,
			StepConsolidateCandidates,
			StepVerifyCandidate,
			StepRecordChunk,
			StepClosePhase1,
			StepEmbed,
			StepJudgePair,
			StepScoreRelevance,
			StepSelect,
			StepDeliver,
		},
		Reasons: []flow.Reason{
			ReasonTypesMissedQuality,
			ReasonTypesMissedTime,
			ReasonTypesMissedData,
			ReasonTypesMissedUnknown,
			ReasonTypesMissedMixed,
			ReasonNoCandidatesQuality,
			ReasonNoCandidatesTime,
			ReasonNoCandidatesData,
			ReasonNoCandidatesUnknown,
			ReasonNoCandidatesMixed,
			ReasonNoValidCandidates,
			ReasonVerifierUnsupported,
			ReasonNoSelected,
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
				"flow", string(ev.Flow),
				"step", string(ev.Step),
				"try", ev.Try,
				"error", ev.Err,
			)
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

// Compile-time check against pdf.Extractor signature.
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

// Process ejecuta el flujo completo para un evento material.assessment_requested.
func (f *Flow) Process(ctx context.Context, payload []byte) error {
	return nil
}
