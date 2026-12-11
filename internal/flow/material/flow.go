package material

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// Kind identifies the material->assessment flow inside the flow engine.
const Kind flow.Kind = "material"

const materialLanguage = "es"

// Material flow steps declared in default.json.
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

// Material-specific reasons that do not derive automatically from on_exhausted or _service.
const (
	ReasonTypesMissedQuality            = flow.Reason("types_missed_quality")
	ReasonTypesMissedTime               = flow.Reason("types_missed_time")
	ReasonTypesMissedData               = flow.Reason("types_missed_data")
	ReasonTypesMissedUnknown            = flow.Reason("types_missed_unknown")
	ReasonTypesMissedMixed              = flow.Reason("types_missed_mixed")
	ReasonNoCandidatesQuality           = flow.Reason("no_candidates_quality")
	ReasonNoCandidatesTime              = flow.Reason("no_candidates_time")
	ReasonNoCandidatesData              = flow.Reason("no_candidates_data")
	ReasonNoCandidatesUnknown           = flow.Reason("no_candidates_unknown")
	ReasonNoCandidatesMixed             = flow.Reason("no_candidates_mixed")
	ReasonNoValidCandidates             = flow.Reason("no_valid_candidates")
	ReasonVerifierUnsupported           = flow.Reason("verifier_unsupported")
	ReasonNoSelected                    = flow.Reason("no_selected")
	ReasonListCandidatesRejectedData    = flow.Reason("list_candidates_rejected_data")
	ReasonListCandidatesRejectedUnknown = flow.Reason("list_candidates_rejected_unknown")
	ReasonDedupeRejectedData            = flow.Reason("dedupe_rejected_data")
	ReasonDedupeRejectedUnknown         = flow.Reason("dedupe_rejected_unknown")
	ReasonRelevanceRejectedData         = flow.Reason("relevance_rejected_data")
	ReasonRelevanceRejectedUnknown      = flow.Reason("relevance_rejected_unknown")
	ReasonQualityRejectedData           = flow.Reason("quality_rejected_data")
	ReasonQualityRejectedUnknown        = flow.Reason("quality_rejected_unknown")
	// ReasonPageRangeOutOfDocument closes a job whose page_from is past the last page.
	ReasonPageRangeOutOfDocument = flow.Reason("page_range_out_of_document")
	// ReasonPageRangeWithoutText closes a job whose requested pages have no readable text.
	ReasonPageRangeWithoutText = flow.Reason("page_range_without_text")
)

// ErrMalformedEvent marks an undecodable or incomplete material.assessment_requested event.
var ErrMalformedEvent = errors.New("evento material.assessment_requested malformado")

// ProposeStepKind returns the StepKind associated with a propose question_type.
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

// Spec declares the 21 steps and flow-specific reasons of the material flow.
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
			ReasonListCandidatesRejectedData, ReasonListCandidatesRejectedUnknown,
			ReasonDedupeRejectedData, ReasonDedupeRejectedUnknown,
			ReasonRelevanceRejectedData, ReasonRelevanceRejectedUnknown,
			ReasonQualityRejectedData, ReasonQualityRejectedUnknown,
			ReasonPageRangeOutOfDocument, ReasonPageRangeWithoutText,
		},
	}
}

// Store abstracts the M2M operations against the learning client for the material lane.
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

// Provider abstracts phase-1 LLM generation calls for the material flow.
type Provider interface {
	DigestChunk(ctx context.Context, in llm.DigestChunkInput) (*llm.DigestChunkResult, error)
	ProposeQuestions(ctx context.Context, in llm.ProposeQuestionsInput) ([]materialpipeline.CandidatePayloadV1, error)
	VerifyCandidate(ctx context.Context, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error)
}

var _ Provider = (*ollama.Provider)(nil)

// DownloaderFunc downloads a file from a presigned URL respecting maxBytes.
type DownloaderFunc func(ctx context.Context, url string, maxBytes int64) ([]byte, error)

var _ DownloaderFunc = m2m.DownloadFile

var _ pdf.Extractor = (interface {
	ExtractWithMetadata(context.Context, io.Reader, pdf.PageRange) (*pdf.ExtractionResult, error)
})(nil)

// DedupeRunner runs reduce pass 1 (deduplication) for a job.
type DedupeRunner interface {
	Run(ctx context.Context, jobID string) (reduce.DedupeReport, error)
}

// RelevanceRunner runs reduce pass 2 (relevance scoring) for a job.
type RelevanceRunner interface {
	Run(ctx context.Context, jobID string) (reduce.RelevanceReport, error)
}

// QualityRunner runs reduce pass 3 (deterministic quality validation) for a job.
type QualityRunner interface {
	Run(ctx context.Context, jobID string) (reduce.QualityReport, error)
}

// SelectionRunner runs reduce pass 4 (final selection) for a job.
type SelectionRunner interface {
	Run(ctx context.Context, jobID string, targetQuestions int) (reduce.SelectionReport, error)
}

var (
	_ DedupeRunner    = (*reduce.DedupePass)(nil)
	_ RelevanceRunner = (*reduce.RelevancePass)(nil)
	_ QualityRunner   = (*reduce.QualityPass)(nil)
	_ SelectionRunner = (*reduce.SelectionPass)(nil)
)

// ReducePasses groups the four reduce passes and the default target question count.
type ReducePasses struct {
	Dedupe                 DedupeRunner
	Relevance              RelevanceRunner
	Quality                QualityRunner
	Selection              SelectionRunner
	TargetQuestionsDefault int
}

// Config holds all dependencies required to construct a material Flow.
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

// Flow executes the material->assessment lane governed by the flow engine.
type Flow struct {
	cfg Config
}

// New constructs a Flow from its configuration.
func New(cfg Config) *Flow {
	return &Flow{cfg: cfg}
}

// EventType returns the event type consumed by this flow.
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

// Process executes the full flow for a material.assessment_requested event.
// It returns an error only for malformed events (ErrMalformedEvent); every other
// outcome is persisted on the job and returns nil.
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

	degraded := job.ChunksDegraded
	healthyDone := job.ChunkCounts["done"] - degraded
	if healthyDone < 0 {
		healthyDone = 0
	}
	tally := flow.Tally{Done: healthyDone, Degraded: degraded, Failed: job.ChunkCounts["failed"]}

	if job.Phase < 1 || job.ChunkCounts["pending"] > 0 {
		if totalChunks(job.ChunkCounts) == 0 {
			if !f.runPhase0(ctx, hb, jobID, pageRangeOf(job)) {
				return nil
			}
		} else {
			f.log().Info("job ya porcionado, la fase 0 no se repite", "job_id", jobID)
		}
		ok, p1Tally := f.runPhase1(ctx, hb, jobID)
		if !ok {
			return nil
		}
		tally.Done += p1Tally.Done
		tally.Degraded += p1Tally.Degraded
		tally.Failed += p1Tally.Failed
		f.runPhase2(ctx, hb, jobID, stageDedupe, nil, tally, false)
		return nil
	}

	stage, cands, ok := f.resolvePhase2Stage(ctx, hb, jobID, job.ReasonCode)
	if !ok {
		return nil
	}
	f.runPhase2(ctx, hb, jobID, stage, cands, tally, false)
	return nil
}

func (f *Flow) readJobState(ctx context.Context, jobID string) (*m2m.PipelineJob, bool) {
	res := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[struct{}, *m2m.PipelineJob]{
		kind: StepTakeJob,
		run: func(stepCtx context.Context, _ struct{}, _ flow.Attempt) flow.Result[*m2m.PipelineJob] {
			job, err := f.cfg.Store.GetJob(stepCtx, jobID)
			return flow.FromError(stepCtx, f.cfg.LearningCause, job, err)
		},
	}, struct{}{})
	if res.Effect != flow.Proceed {
		if res.Cause == flow.CauseData {
			errMsg := ""
			if res.Err != nil {
				errMsg = res.Err.Error()
			}
			f.log().Warn("el job no se puede leer ni tomar (dato), se omite", "job_id", jobID, "error", errMsg)
			return nil, false
		}
		f.settleFailure(ctx, nil, jobID, 0, res.Step, res.Effect, res.Reason, res.Err)
		return nil, false
	}
	return res.Value, true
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
		if res.Cause == flow.CauseData {
			errMsg := ""
			if res.Err != nil {
				errMsg = res.Err.Error()
			}
			f.log().Warn("el job no se puede leer ni tomar (dato), se omite", "job_id", jobID, "error", errMsg)
			return false
		}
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
