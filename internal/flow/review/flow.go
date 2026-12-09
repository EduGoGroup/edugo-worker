package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-shared/messaging/events"
	"github.com/EduGoGroup/edugo-worker/internal/application/processor"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/schoolsettings"
)

// Kind identifies the review flow inside the flow engine.
const Kind flow.Kind = "review"

// EventType is the event the review flow consumes. Literal: edugo-shared has no
// constant for it (MEJ-18).
const EventType = processor.EventTypeAttemptReviewRequested

// Review flow steps declared in default.json (flows.review.steps).
const (
	StepSettings       flow.StepKind = "settings"
	StepClaim          flow.StepKind = "claim"
	StepListPending    flow.StepKind = "list_pending"
	StepReviewAnswer   flow.StepKind = "review_answer"
	StepJudgePair      flow.StepKind = "judge_pair"
	StepExtractIdeas   flow.StepKind = "extract_ideas"
	StepCheckCriterion flow.StepKind = "check_criterion"
	StepWriteReview    flow.StepKind = "write_review"
	StepWriteMark      flow.StepKind = "write_mark"
	StepFinalize       flow.StepKind = "finalize"
)

// Modes and flows of the per-school review policy.
const (
	modeOff     = schoolsettings.ReviewModeOff
	modeAPI     = schoolsettings.ReviewModeAPI
	flowTeacher = schoolsettings.ReviewFlowTeacher
	flowDirect  = schoolsettings.ReviewFlowDirect
)

// deadlineMargin is what the flow keeps of the lock to release it: the attempt's
// deadline is the claim plus flows.review.lock minus this margin (D2).
const deadlineMargin = 5 * time.Second

// reasonNoProvider is the report text when the school's mode has no provider.
const reasonNoProvider = "provider_missing"

// Spec declares the ten steps of the review flow. Every reason derives from on_exhausted
// or from a step's _service, so it declares none of its own.
func Spec() flow.Spec {
	return flow.Spec{
		Flow: Kind,
		Steps: []flow.StepKind{
			StepSettings, StepClaim, StepListPending, StepReviewAnswer, StepJudgePair,
			StepExtractIdeas, StepCheckCriterion, StepWriteReview, StepWriteMark, StepFinalize,
		},
	}
}

// Learning is the subset of the learning M2M client the review flow uses.
// *m2m.LearningClient satisfies it.
type Learning interface {
	Claim(ctx context.Context, attemptID string) error
	ReleaseClaim(ctx context.Context, attemptID string) error
	GetPendingAnswers(ctx context.Context, attemptID string) (m2m.PendingAnswersResponse, error)
	PostAnswerReview(ctx context.Context, attemptID, answerID string, review m2m.AnswerReviewRequest) (m2m.AnswerReviewResponse, error)
	MarkAnswerReason(ctx context.Context, attemptID, answerID, reasonCode string) error
	FinalizeAttempt(ctx context.Context, attemptID string) (m2m.FinalizeResponse, error)
}

// Config wires the review flow.
type Config struct {
	Engine    *flow.Engine
	Settings  schoolsettings.Reader
	Learning  Learning
	Reporter  m2m.FailureReporter // nil: no report
	Executors map[string]Executor // by mode: "local", "api"
	Edges     flow.Translator     // nil: NewLearningTranslator()
	Lock      time.Duration       // flows.review.lock
	Clock     func() time.Time    // nil: time.Now; the engine must share it (flow.WithClock)
	Logger    logger.Logger
}

// Flow is the review flow: one attempt per message, one child per pending answer.
type Flow struct {
	eng       *flow.Engine
	settings  schoolsettings.Reader
	learning  Learning
	reporter  m2m.FailureReporter
	executors map[string]Executor
	edges     flow.Translator
	lock      time.Duration
	now       func() time.Time
	log       logger.Logger
}

// New validates cfg and builds the flow.
func New(cfg Config) (*Flow, error) {
	switch {
	case cfg.Engine == nil:
		return nil, errors.New("review flow: engine required")
	case cfg.Settings == nil || cfg.Learning == nil:
		return nil, errors.New("review flow: settings and learning clients required")
	case cfg.Lock <= deadlineMargin:
		return nil, fmt.Errorf("review flow: flows.review.lock (%s) must exceed %s", cfg.Lock, deadlineMargin)
	case cfg.Logger == nil:
		return nil, errors.New("review flow: logger required")
	}
	f := &Flow{
		eng: cfg.Engine, settings: cfg.Settings, learning: cfg.Learning, reporter: cfg.Reporter,
		executors: cfg.Executors, edges: cfg.Edges, lock: cfg.Lock, now: cfg.Clock, log: cfg.Logger,
	}
	if f.edges == nil {
		f.edges = NewLearningTranslator()
	}
	if f.now == nil {
		f.now = time.Now
	}
	return f, nil
}

// EventType satisfies processor.Processor.
func (f *Flow) EventType() string { return EventType }

// Process runs the review of one attempt. It returns an error only for a malformed
// event (wrapping processor.ErrMalformedEvent, so the decorator reports it as data):
// every other ending is written in learning (marks, report) and the message is acked.
func (f *Flow) Process(ctx context.Context, payload []byte) error {
	evt, err := decodeEvent(payload)
	if err != nil {
		return fmt.Errorf("%w: %v", processor.ErrMalformedEvent, err)
	}
	attemptID := evt.Payload.AttemptID

	set := flow.Run(ctx, f.eng, Kind, flow.StepFunc[string, m2m.SchoolSettings]{K: StepSettings,
		Fn: func(ctx context.Context, schoolID string, _ flow.Attempt) flow.Result[m2m.SchoolSettings] {
			s, err := f.settings.GetSettings(ctx, schoolID)
			return flow.FromError(ctx, f.edges, s, err)
		}}, evt.Payload.SchoolID)
	if set.Effect != flow.Proceed {
		f.closeStopped(ctx, attemptID, stop(set).End, set.Err, false)
		return nil
	}
	mode := schoolsettings.ValueOr(set.Value, schoolsettings.KeyReviewMode, modeOff)
	reviewFlow := schoolsettings.ValueOr(set.Value, schoolsettings.KeyReviewFlow, flowTeacher)
	if mode == modeOff {
		f.log.Info("review apagado para la escuela, se ignora (ACK)",
			"attempt_id", attemptID, "school_id", evt.Payload.SchoolID, "mode", mode)
		f.reportNotApplicable(ctx, attemptID)
		return nil
	}
	ex, ok := f.executors[mode]
	if !ok || ex.Provider == nil || ex.Cause == nil {
		f.log.Error("no hay proveedor para el modo de revisión de la escuela",
			"attempt_id", attemptID, "school_id", evt.Payload.SchoolID, "mode", mode)
		f.reportFailure(ctx, attemptID, flow.CauseData, reasonNoProvider, "mode="+mode)
		return nil
	}

	turnCtx, releaseTurn, err := f.holdTurn(ctx, attemptID, ex)
	if err != nil {
		f.log.Warn(flow.LogFlowParked, "flow", string(Kind), "attempt_id", attemptID,
			"reason", string(flow.ReasonShutdown), "error", err.Error())
		f.reportFailure(ctx, attemptID, flow.CauseService, flow.ReasonShutdown, err.Error())
		return nil
	}
	defer releaseTurn()
	f.preload(turnCtx, attemptID, ex)

	claim := flow.Run(turnCtx, f.eng, Kind, flow.StepFunc[string, bool]{K: StepClaim,
		Fn: func(ctx context.Context, id string, _ flow.Attempt) flow.Result[bool] {
			err := f.learning.Claim(ctx, id)
			if errors.Is(err, m2m.ErrClaimConflict) {
				f.log.Info("intento no reclamable, se abstiene (ACK)",
					"attempt_id", id, "causa", claimConflictCause(err), "motivo", err.Error())
				return flow.Pass(false)
			}
			return flow.FromError(ctx, f.edges, true, err)
		}}, attemptID)
	if claim.Effect != flow.Proceed {
		f.closeStopped(ctx, attemptID, stop(claim).End, claim.Err, false)
		return nil
	}
	if !claim.Value {
		return nil
	}

	runCtx, cancel := context.WithDeadline(turnCtx, f.now().Add(f.lock-deadlineMargin))
	defer cancel()
	f.reviewAttempt(runCtx, ctx, attemptID, reviewFlow, ex, evt.Payload.Answers)
	return nil
}

// reviewAttempt is everything that runs with the lock held: list, children and closure.
// runCtx carries the deadline; msgCtx is the message's, for release and report.
func (f *Flow) reviewAttempt(runCtx, msgCtx context.Context, attemptID, reviewFlow string, ex Executor, refs []events.AttemptReviewAnswerRef) {
	list := flow.Run(runCtx, f.eng, Kind, flow.StepFunc[string, []m2m.PendingAnswer]{K: StepListPending,
		Fn: func(ctx context.Context, id string, _ flow.Attempt) flow.Result[[]m2m.PendingAnswer] {
			resp, err := f.learning.GetPendingAnswers(ctx, id)
			return flow.FromError(ctx, f.edges, resp.Answers, err)
		}}, attemptID)
	if list.Effect != flow.Proceed {
		f.closeStopped(msgCtx, attemptID, stop(list).End, list.Err, true)
		return
	}

	// Any short_answer forces the teacher flow: its review is a proposal the teacher
	// must check. Only a 100% open_ended attempt with flow=direct is finalized.
	hasShortAnswer := false
	for _, a := range refs {
		if a.QuestionType == llm.QuestionTypeShortAnswer {
			hasShortAnswer = true
			break
		}
	}
	finalizeAtEnd := reviewFlow == flowDirect && !hasShortAnswer
	pending := list.Value

	if len(pending) == 0 {
		if finalizeAtEnd {
			f.finalize(runCtx, msgCtx, attemptID, "sin pendientes (posible redelivery)")
			return
		}
		f.log.Info("review sin pendientes, flujo teacher/short_answer: release-claim",
			"attempt_id", attemptID, "mode", ex.Mode, "flow", reviewFlow, "has_short_answer", hasShortAnswer)
		f.releaseClaim(msgCtx, attemptID, "sin pendientes (posible redelivery)")
		return
	}

	// A marked answer is skipped without the model (minor 4): the resume does not pay
	// for it again.
	marks := map[string]string{}
	var todo []m2m.PendingAnswer
	for _, a := range pending {
		if a.AIReviewReason != "" {
			marks[a.AnswerID] = a.AIReviewReason
			continue
		}
		todo = append(todo, a)
	}
	if len(todo) == 0 {
		f.log.Info("todo lo pendiente ya estaba marcado para la docente", "attempt_id", attemptID, "marked", len(marks))
		f.closeMarked(msgCtx, attemptID, pending, marks)
		return
	}

	tally, stopped := flow.Children(runCtx, f.eng, Kind, todo, f.runChild(ex, attemptID), f.markStep(attemptID, marks))
	if stopped != nil {
		f.closeStopped(msgCtx, attemptID, *stopped, nil, true)
		return
	}
	if len(marks) > 0 || tally.Waiting > 0 || tally.Failed > 0 {
		f.closeMarked(msgCtx, attemptID, pending, marks)
		return
	}
	if finalizeAtEnd {
		f.finalize(runCtx, msgCtx, attemptID, "todas las respuestas revisadas")
		return
	}
	f.log.Info("review completada, flujo teacher/short_answer: release-claim (sin finalize)",
		"attempt_id", attemptID, "answers", len(pending), "has_short_answer", hasShortAnswer)
	f.releaseClaim(msgCtx, attemptID, "revisión completada, intento queda para el profesor")
}

// closeMarked closes an attempt with answers left for the teacher: release the lock,
// no finalize, and report the first mark in list order (class data).
func (f *Flow) closeMarked(msgCtx context.Context, attemptID string, pending []m2m.PendingAnswer, marks map[string]string) {
	first := ""
	for _, a := range pending {
		if r, ok := marks[a.AnswerID]; ok {
			first = r
			break
		}
	}
	f.releaseClaim(msgCtx, attemptID, "quedan respuestas para la docente")
	f.reportFailure(msgCtx, attemptID, markCause(first), flow.Reason(first),
		fmt.Sprintf("%d respuesta(s) para la docente", len(marks)))
}

// closeStopped closes an attempt that a step stopped: parked (service, no_time_left,
// shutdown) reports service, so the sweep republishes; failed reports data. With the
// lock held, it is released first.
func (f *Flow) closeStopped(msgCtx context.Context, attemptID string, end flow.ChildEnd, err error, locked bool) {
	detail := flow.CauseService
	logMsg := flow.LogFlowParked
	if end.State != flow.ChildParked {
		logMsg = "flujo fallido"
		detail = end.Cause
		if detail == "" || detail == flow.CauseService {
			detail = flow.CauseData
		}
	}
	f.log.Warn(logMsg, "flow", string(Kind), "attempt_id", attemptID, "step", string(end.Step),
		"cause", string(end.Cause), "reason", string(end.Reason), "error", errText(err))
	if locked {
		f.releaseClaim(msgCtx, attemptID, "revisión detenida: "+string(end.Reason))
	}
	f.reportFailure(msgCtx, attemptID, detail, end.Reason, errText(err))
}

// finalize closes the attempt (flow direct); learning makes it idempotent.
func (f *Flow) finalize(runCtx, msgCtx context.Context, attemptID, reason string) {
	st := flow.Run(runCtx, f.eng, Kind, flow.StepFunc[string, m2m.FinalizeResponse]{K: StepFinalize,
		Fn: func(ctx context.Context, id string, _ flow.Attempt) flow.Result[m2m.FinalizeResponse] {
			resp, err := f.learning.FinalizeAttempt(ctx, id)
			return flow.FromError(ctx, f.edges, resp, err)
		}}, attemptID)
	if st.Effect != flow.Proceed {
		f.closeStopped(msgCtx, attemptID, stop(st).End, st.Err, true)
		return
	}
	f.log.Info("attempt finalizado (flow direct)", "attempt_id", attemptID, "status", st.Value.Status, "motivo", reason)
}

// holdTurn waits for the inference turn of the executor's host and returns the context
// that carries it, so the review's calls do not wait again (HU-IA.10). The wait is
// logged on its own line.
func (f *Flow) holdTurn(ctx context.Context, attemptID string, ex Executor) (context.Context, func(), error) {
	if ex.Turns == nil {
		return ctx, func() {}, nil
	}
	start := time.Now()
	held, release, err := ex.Turns.Hold(ctx)
	if err != nil {
		return ctx, func() {}, fmt.Errorf("esperando turno de inferencia de attempt %s: %w", attemptID, err)
	}
	taken := time.Now()
	f.log.Info("turno de inferencia tomado",
		"attempt_id", attemptID, "limiter", ex.Turns.Name(), "wait_ms", taken.Sub(start).Milliseconds())
	return held, func() {
		release()
		f.log.Info("turno de inferencia soltado",
			"attempt_id", attemptID, "limiter", ex.Turns.Name(), "held_ms", time.Since(taken).Milliseconds())
	}, nil
}

// preload loads the executor's model with the turn held and before the lock, so the
// load does not run inside the first row's timeout. A failure is logged: the first call
// loads it anyway.
func (f *Flow) preload(ctx context.Context, attemptID string, ex Executor) {
	if ex.Preload == nil {
		return
	}
	if err := ex.Preload(ctx); err != nil {
		f.log.Warn("no se pudo cargar el modelo antes del candado, se sigue",
			"attempt_id", attemptID, "error", err.Error())
	}
}

// decodeEvent decodes and validates the minimum fields of the event. It does not reuse
// the shared constructor, which regenerates the Timestamp.
func decodeEvent(payload []byte) (events.AttemptReviewRequestedEvent, error) {
	var evt events.AttemptReviewRequestedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return evt, fmt.Errorf("decode: %v", err)
	}
	switch {
	case evt.EventType != EventType:
		return evt, fmt.Errorf("event_type inesperado: %q", evt.EventType)
	case evt.Payload.AttemptID == "":
		return evt, errors.New("attempt_id vacío")
	case evt.Payload.AssessmentID == "":
		return evt, errors.New("assessment_id vacío")
	case evt.Payload.SchoolID == "":
		return evt, errors.New("school_id vacío")
	case len(evt.Payload.Answers) == 0:
		return evt, errors.New("answers vacío")
	}
	return evt, nil
}
