package prep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/questionprep"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// Kind identifies the preparation flow inside the flow engine.
const Kind flow.Kind = "prep"

// EventType is the event the preparation flow consumes.
const EventType = events.EventTypeQuestionPrepRequested

// Preparation flow steps declared in default.json (flows.prep.steps).
const (
	StepGetSource       flow.StepKind = "get_source"
	StepSettings        flow.StepKind = "settings"
	StepPrepareQuestion flow.StepKind = "prepare_question"
	StepSavePrep        flow.StepKind = "save_prep"
	StepReportFailure   flow.StepKind = "report_failure"
	StepMarkFailed      flow.StepKind = "mark_failed"
)

// settingKeyPrepMode is the per-school key that governs the preparation. It reuses the
// review's (D-042.8): the preparation exists to feed the review, so a school with the AI
// review off has nothing to prepare. Same values off|local|api.
const settingKeyPrepMode = schoolsettings.KeyReviewMode

// prepLanguage is the language asked of the model for the preparation (global rule).
const prepLanguage = "es"

// Reasons of the endings that are rules of the flow, not rows of the policy.
const (
	reasonNoProvider      = "provider_missing"
	reasonUnsupportedType = "question_type_unsupported"
	reasonNoneRejected    = "mark_none_rejected"
	reasonNoneService     = "mark_none_service"
)

// logFlowFailed is the line of a flow that ends failed.
const logFlowFailed = "flujo fallido"

// ErrMalformedPrepEvent marks a question.prep_requested event that cannot be decoded or
// is invalid. It is the only error Process returns: it wraps processor.ErrMalformedEvent,
// so the message is dead-lettered and the decorator reports it as data.
var ErrMalformedPrepEvent = fmt.Errorf("%w: evento question.prep_requested", processor.ErrMalformedEvent)

// Spec declares the six steps of the preparation flow. Every reason the engine settles
// derives from on_exhausted or from a step's _service, so it declares none of its own;
// the reasons of the rules outside the engine (above) only travel in the report.
func Spec() flow.Spec {
	return flow.Spec{
		Flow: Kind,
		Steps: []flow.StepKind{
			StepGetSource, StepSettings, StepPrepareQuestion, StepSavePrep, StepReportFailure, StepMarkFailed,
		},
	}
}

// Learning is the subset of the learning M2M preparation client the flow uses.
// *m2m.LearningPrepClient satisfies it.
type Learning interface {
	// GetPrepSource reads the question's fresh source (text, type, canonical answer,
	// explanation, pending feedback, current hash, school).
	GetPrepSource(ctx context.Context, questionID string) (m2m.PrepSourceResponse, error)
	// SavePrep stores the artifact with optimistic concurrency by hash; a
	// m2m.ErrPrepHashConflict (409) means the teacher edited meanwhile.
	SavePrep(ctx context.Context, questionID string, req m2m.SavePrepRequest) error
	// SetPrepOutcome closes the preparation as failed or none, without an artifact.
	SetPrepOutcome(ctx context.Context, questionID string, req m2m.SetPrepStatusRequest) (m2m.SetPrepStatusResponse, error)
}

// Executor is the preparation's executor in one mode (local or api): the provider and
// its error translator. The preparation takes its inference turn per call, inside the
// provider, so it holds none.
type Executor struct {
	Provider llm.LLMProvider
	Cause    flow.Translator
}

// Config wires the preparation flow.
type Config struct {
	Engine    *flow.Engine
	Settings  schoolsettings.Reader
	Learning  Learning
	Reporter  m2m.FailureReporter // nil: no report
	Executors map[string]Executor // by mode: "local", "api"
	Edges     flow.Translator     // nil: NewLearningTranslator()
	Logger    logger.Logger
}

// Flow is the preparation flow: one question per message.
type Flow struct {
	eng       *flow.Engine
	settings  schoolsettings.Reader
	learning  Learning
	reporter  m2m.FailureReporter
	executors map[string]Executor
	edges     flow.Translator
	log       logger.Logger
}

// New validates cfg and builds the flow.
func New(cfg Config) (*Flow, error) {
	switch {
	case cfg.Engine == nil:
		return nil, errors.New("prep flow: engine required")
	case cfg.Settings == nil || cfg.Learning == nil:
		return nil, errors.New("prep flow: settings and learning clients required")
	case cfg.Logger == nil:
		return nil, errors.New("prep flow: logger required")
	}
	f := &Flow{
		eng: cfg.Engine, settings: cfg.Settings, learning: cfg.Learning, reporter: cfg.Reporter,
		executors: cfg.Executors, edges: cfg.Edges, log: cfg.Logger,
	}
	if f.edges == nil {
		f.edges = NewLearningTranslator()
	}
	return f, nil
}

// EventType satisfies processor.Processor.
func (f *Flow) EventType() string { return EventType }

// stopped is how a step that did not proceed settled, without its value.
type stopped struct {
	effect flow.Effect
	step   flow.StepKind
	cause  flow.Cause
	reason flow.Reason
	err    error
}

func stopOf[T any](s flow.Settled[T]) stopped {
	return stopped{effect: s.Effect, step: s.Step, cause: s.Cause, reason: s.Reason, err: s.Err}
}

// fetched is what get_source returns: the source, or gone if the question was deleted.
type fetched struct {
	src  m2m.PrepSourceResponse
	gone bool
}

// Process runs the preparation of one question. It returns an error only for a malformed
// event: every other ending is written in learning (ready, failed, none, the report) and
// the message is acked, so nothing else reaches the dead-letter queue.
func (f *Flow) Process(ctx context.Context, payload []byte) error {
	evt, err := decodeEvent(payload)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMalformedPrepEvent, err)
	}
	questionID, reason := evt.Payload.QuestionID, evt.Payload.Reason

	// The event carries no content (D-042.3): the fresh source is read by M2M.
	got := flow.Run(ctx, f.eng, Kind, flow.StepFunc[string, fetched]{K: StepGetSource,
		Fn: func(ctx context.Context, id string, _ flow.Attempt) flow.Result[fetched] {
			src, err := f.learning.GetPrepSource(ctx, id)
			if sourceGone(err) {
				return flow.Pass(fetched{gone: true})
			}
			return flow.FromError(ctx, f.edges, fetched{src: src}, err)
		}}, questionID)
	if got.Effect != flow.Proceed {
		st := stopOf(got)
		if st.effect == flow.ParkFlow {
			f.park(ctx, questionID, st)
			return nil
		}
		// Without source there is no hash: nothing can be written in learning.
		f.logFailed(questionID, st.step, st.cause, st.reason, st.err)
		return nil
	}
	if got.Value.gone {
		f.log.Info("la pregunta ya no existe, la preparación termina sin trabajo (ACK)",
			"question_id", questionID, "reason", reason)
		return nil
	}
	src := got.Value.src

	// Only ready is skipped (HU-IA.4): ready means «the stored artifact is this hash's»,
	// because every path that asks for work sets pending before publishing. A pending or
	// a failed question runs even if its hash matches.
	if src.LLMPrepStatus == m2m.PrepStatusReady {
		f.log.Info("preparación ya lista, no se repite", "question_id", questionID, "reason", reason)
		return nil
	}

	set := flow.Run(ctx, f.eng, Kind, flow.StepFunc[string, m2m.SchoolSettings]{K: StepSettings,
		Fn: func(ctx context.Context, schoolID string, _ flow.Attempt) flow.Result[m2m.SchoolSettings] {
			s, err := f.settings.GetSettings(ctx, schoolID)
			return flow.FromError(ctx, f.edges, s, err)
		}}, src.SchoolID)
	if set.Effect != flow.Proceed {
		f.closeStopped(ctx, src, stopOf(set))
		return nil
	}
	mode := schoolsettings.ValueOr(set.Value, settingKeyPrepMode, schoolsettings.ReviewModeOff)
	if mode == schoolsettings.ReviewModeOff {
		f.closeOff(ctx, src, reason)
		return nil
	}

	ex, ok := f.executors[mode]
	if !ok || ex.Provider == nil || ex.Cause == nil {
		f.closeFailed(ctx, src, "", flow.CauseData, reasonNoProvider, fmt.Errorf("no hay LLMProvider para mode=%q", mode))
		return nil
	}
	// Only short_answer and open_ended have a preparation: any other type is an event
	// that should not have been published (debt 190).
	if src.QuestionType != questionprep.QuestionTypeShortAnswer && src.QuestionType != questionprep.QuestionTypeOpenEnded {
		f.closeFailed(ctx, src, "", flow.CauseData, reasonUnsupportedType,
			fmt.Errorf("question_type %q no admite preparación", src.QuestionType))
		return nil
	}

	feedback := deref(src.LLMPrepFeedback)
	prepared := flow.Run(ctx, f.eng, Kind, f.prepareStep(ex, src), llm.PrepRequest{
		QuestionType:  src.QuestionType,
		QuestionText:  src.QuestionText,
		CorrectAnswer: deref(src.CorrectAnswer),
		Explanation:   deref(src.Explanation),
		Feedback:      feedback,
		Language:      prepLanguage,
	})
	if prepared.Effect != flow.Proceed {
		f.closeStopped(ctx, src, stopOf(prepared))
		return nil
	}

	// The write goes with the hash the flow worked with (optimistic concurrency, D-042.5)
	// and consumed_feedback if the prompt used the teacher's comment (D-042.7).
	consumedFeedback := strings.TrimSpace(feedback) != ""
	saved := flow.Run(ctx, f.eng, Kind, flow.StepFunc[m2m.SavePrepRequest, bool]{K: StepSavePrep,
		Fn: func(ctx context.Context, req m2m.SavePrepRequest, _ flow.Attempt) flow.Result[bool] {
			err := f.learning.SavePrep(ctx, src.QuestionID, req)
			if errors.Is(err, m2m.ErrPrepHashConflict) {
				return flow.Pass(false)
			}
			return flow.FromError(ctx, f.edges, true, err)
		}}, m2m.SavePrepRequest{LLMPrep: prepared.Value, SourceHash: src.SourceHash, ConsumedFeedback: consumedFeedback})
	if saved.Effect != flow.Proceed {
		f.closeStopped(ctx, src, stopOf(saved))
		return nil
	}
	if !saved.Value {
		// 409: the teacher edited meanwhile and the update already republished with
		// fresh data. The old artifact is dropped without noise.
		f.log.Info("prep descartado: la pregunta se editó en medio (409), el update re-encoló (ACK)",
			"question_id", src.QuestionID, "reason", reason)
		return nil
	}
	f.log.Info("pregunta preparada por LLM",
		"question_id", src.QuestionID,
		"question_type", src.QuestionType,
		"reason", reason,
		"mode", mode,
		"consumed_feedback", consumedFeedback,
		"provider", ex.Provider.Name(),
	)
	return nil
}

// prepareStep is the model call as an engine step: it asks for the artifact and validates
// it against the llm_prep v1 contract inside the step, so an invalid output spends an
// attempt as quality and the retry goes at the row's temperature. An invalid artifact is
// never stored (it would poison the review, D-042.2).
func (f *Flow) prepareStep(ex Executor, src m2m.PrepSourceResponse) flow.StepFunc[llm.PrepRequest, json.RawMessage] {
	return flow.StepFunc[llm.PrepRequest, json.RawMessage]{K: StepPrepareQuestion,
		Fn: func(ctx context.Context, req llm.PrepRequest, at flow.Attempt) flow.Result[json.RawMessage] {
			if at.Temperature != nil {
				t := *at.Temperature
				req.Temperature = &t
			}
			raw, err := ex.Provider.PrepareQuestion(ctx, req)
			if err != nil {
				res := flow.FromError[json.RawMessage](ctx, ex.Cause, nil, err)
				if res.Cause == flow.CauseQuality {
					f.logInvalid(src, ex, at.N, err)
				}
				return res
			}
			if _, verr := questionprep.Validate(raw, src.QuestionType); verr != nil {
				f.logInvalid(src, ex, at.N, verr)
				return flow.Retry[json.RawMessage](flow.CauseQuality, verr)
			}
			return flow.Pass(raw)
		}}
}

func (f *Flow) logInvalid(src m2m.PrepSourceResponse, ex Executor, attempt int, cause error) {
	f.log.Warn("prep del LLM inválido, se descarta (no se persiste)",
		"question_id", src.QuestionID,
		"question_type", src.QuestionType,
		"provider", ex.Provider.Name(),
		"attempt", attempt,
		"motivo", cause.Error(),
	)
}

// closeOff closes a preparation the school turned off: the question is left none and
// «no aplica» is reported. It runs outside the engine, as before. If the none write
// fails, the flow parks (or fails on a 4xx) instead of returning an error: with the
// lane on the transport hooks an error would dead-letter the message.
func (f *Flow) closeOff(ctx context.Context, src m2m.PrepSourceResponse, reason string) {
	if _, err := f.learning.SetPrepOutcome(ctx, src.QuestionID, m2m.SetPrepStatusRequest{
		Status: m2m.PrepStatusNone, SourceHash: src.SourceHash,
	}); err != nil {
		if f.edges.Cause(ctx, err) == flow.CauseData {
			f.closeFailed(ctx, src, "", flow.CauseData, reasonNoneRejected, err)
			return
		}
		f.park(ctx, src.QuestionID, stopped{cause: flow.CauseService, reason: reasonNoneService, err: err})
		return
	}
	f.log.Info("preparación apagada para la escuela (llm.review.mode=off), se ignora (ACK)",
		"question_id", src.QuestionID, "school_id", src.SchoolID, "reason", reason)
	f.reportOff(ctx, src.QuestionID)
}

// closeStopped closes a preparation that a step stopped: parked (service, shutdown)
// reports service so the sweep republishes; anything else fails the flow.
func (f *Flow) closeStopped(ctx context.Context, src m2m.PrepSourceResponse, st stopped) {
	if st.effect == flow.ParkFlow {
		f.park(ctx, src.QuestionID, st)
		return
	}
	f.closeFailed(ctx, src, st.step, st.cause, st.reason, st.err)
}

// closeFailed closes a preparation as failed: first the report (the row in «lo fallado»,
// with its fine-grained cause), then the question's failed state (minor 2). If the report
// does not get through the question is left pending: failed without a row would be
// invisible, and an orphaned pending question is republished by the sweep.
func (f *Flow) closeFailed(ctx context.Context, src m2m.PrepSourceResponse, step flow.StepKind, detail flow.Cause, reason flow.Reason, cause error) {
	if detail == "" || detail == flow.CauseService {
		detail = flow.CauseData
	}
	f.logFailed(src.QuestionID, step, detail, reason, cause)

	if f.reporter != nil {
		rep := flow.Run(ctx, f.eng, Kind, flow.StepFunc[string, m2m.FailureReportResponse]{K: StepReportFailure,
			Fn: func(ctx context.Context, id string, _ flow.Attempt) flow.Result[m2m.FailureReportResponse] {
				out, err := f.sendReport(ctx, id, detail, reason, errText(cause))
				return flow.FromError(ctx, f.edges, out, err)
			}}, src.QuestionID)
		if rep.Effect != flow.Proceed {
			f.logReportLost(src.QuestionID, detail, rep.Reason, rep.Err)
			return
		}
		f.logReported(src.QuestionID, detail, reason, rep.Value.Status)
	}

	mark := flow.Run(ctx, f.eng, Kind, flow.StepFunc[string, m2m.SetPrepStatusResponse]{K: StepMarkFailed,
		Fn: func(ctx context.Context, id string, _ flow.Attempt) flow.Result[m2m.SetPrepStatusResponse] {
			out, err := f.learning.SetPrepOutcome(ctx, id, m2m.SetPrepStatusRequest{
				Status: m2m.PrepStatusFailed, SourceHash: src.SourceHash,
			})
			return flow.FromError(ctx, f.edges, out, err)
		}}, src.QuestionID)
	switch mark.Effect {
	case flow.Proceed:
		f.log.Info("preparación marcada failed", "question_id", src.QuestionID,
			"applied", mark.Value.Applied, "conflict", mark.Value.Conflict, "motivo", string(reason))
	case flow.ParkFlow:
		// The row is already failed and a service report does not move it: the question
		// stays pending but visible in «lo fallado».
		f.park(ctx, src.QuestionID, stopOf(mark))
	default:
		f.log.Warn("no se pudo marcar failed la preparación (queda pending)",
			"question_id", src.QuestionID, "error", errText(mark.Err), "motivo", string(reason))
	}
}

// park leaves the question pending and reports service: the row is left retrying and
// learning's sweep republishes the message. The resume starts from scratch.
func (f *Flow) park(ctx context.Context, questionID string, st stopped) {
	f.log.Warn(flow.LogFlowParked, "flow", string(Kind), "question_id", questionID, "step", string(st.step),
		"cause", string(flow.CauseService), "reason", string(st.reason), "error", errText(st.err))
	f.reportParked(ctx, questionID, st.reason, errText(st.err))
}

func (f *Flow) logFailed(questionID string, step flow.StepKind, cause flow.Cause, reason flow.Reason, err error) {
	f.log.Warn(logFlowFailed, "flow", string(Kind), "question_id", questionID, "step", string(step),
		"cause", string(cause), "reason", string(reason), "error", errText(err))
}

// decodeEvent decodes and validates the minimum fields of the event.
func decodeEvent(payload []byte) (events.QuestionPrepRequestedEvent, error) {
	var evt events.QuestionPrepRequestedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return evt, fmt.Errorf("decode: %v", err)
	}
	switch {
	case evt.EventType != EventType:
		return evt, fmt.Errorf("event_type inesperado: %q", evt.EventType)
	case evt.Payload.QuestionID == "":
		return evt, errors.New("question_id vacío")
	case evt.Payload.AssessmentID == "":
		return evt, errors.New("assessment_id vacío")
	}
	return evt, nil
}

// deref returns the pointed string, or "" for nil.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
