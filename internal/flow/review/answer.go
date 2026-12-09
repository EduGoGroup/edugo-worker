package review

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/openended"
	"github.com/EduGoGroup/edugo-worker/internal/questionprep"
	"github.com/EduGoGroup/edugo-worker/internal/shortanswer"
)

// reviewLanguage es el idioma de los prompts de la revisión.
const reviewLanguage = "es"

// answerOutcome es la revisión de una respuesta con el último error del paso que la paró.
type answerOutcome struct {
	ReviewLaneResult
	stopErr error
}

// modelSteps hace las llamadas al modelo de UNA respuesta como pasos del motor. Ningún
// paso del modelo devuelve Fatal: un 4xx del proveedor (dato) gasta sus intentos y la
// respuesta va a la docente, nunca a ChildFailed.
type modelSteps struct {
	eng  *flow.Engine
	ex   Executor
	prov *meteredProvider
	log  logger.Logger
}

// childResult convierte la respuesta de una llamada de un paso del hijo en el resultado
// de un intento: dato se reintenta como cualquier otra causa, así que al agotarse la
// respuesta va a la docente (la tabla del §2 no tiene «child: failed»).
func childResult[T any](ctx context.Context, tr flow.Translator, v T, err error) flow.Result[T] {
	r := flow.FromError(ctx, tr, v, err)
	if r.Outcome == flow.Fatal {
		return flow.Retry[T](r.Cause, r.Err)
	}
	return r
}

// retryNote deja dicho en el log que el reintento por API no lleva su temperatura: el
// proveedor de pago nunca la mandó, así que repite la misma petición.
func (s modelSteps) retryNote(step flow.StepKind, at flow.Attempt) {
	if at.N > 1 && s.ex.Mode == modeAPI {
		s.log.Info("reintento por API sin temperatura propia (el proveedor no la envía)",
			"answer_id", s.prov.answerID, "step", string(step), "try", at.N)
	}
}

// stop convierte un paso que no siguió en la parada de la respuesta.
func stop[T any](st flow.Settled[T]) *StopError {
	end, ok := st.End()
	if !ok {
		end = flow.ChildEnd{State: flow.ChildFlowFailed, Step: st.Step, Cause: st.Cause, Reason: st.Reason}
	}
	return &StopError{End: end, Err: st.Err}
}

func (s modelSteps) reviewAnswer(ctx context.Context, req llm.ReviewRequest) (llm.ReviewResult, error) {
	st := flow.Run(ctx, s.eng, Kind, flow.StepFunc[llm.ReviewRequest, llm.ReviewResult]{K: StepReviewAnswer,
		Fn: func(ctx context.Context, in llm.ReviewRequest, at flow.Attempt) flow.Result[llm.ReviewResult] {
			s.retryNote(StepReviewAnswer, at)
			in.Temperature = at.Temperature
			res, err := s.prov.ReviewAnswer(ctx, in)
			if err == nil {
				res, err = llm.ValidateVerdictOutput(res, llm.ReviewVerdicts(in.QuestionType))
			}
			return childResult(ctx, s.ex.Cause, res, err)
		}}, req)
	if st.Effect != flow.Proceed {
		return llm.ReviewResult{}, stop(st)
	}
	return st.Value, nil
}

// JudgePair satisface shortanswer.PairJudge con el paso judge_pair.
func (s modelSteps) JudgePair(ctx context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	st := flow.Run(ctx, s.eng, Kind, flow.StepFunc[llm.PairEquivalenceRequest, llm.ReviewResult]{K: StepJudgePair,
		Fn: func(ctx context.Context, in llm.PairEquivalenceRequest, at flow.Attempt) flow.Result[llm.ReviewResult] {
			s.retryNote(StepJudgePair, at)
			in.Temperature = at.Temperature
			res, err := s.prov.JudgePairEquivalence(ctx, in)
			if err == nil {
				res, err = llm.ValidateVerdictOutput(res, llm.BinaryVerdicts)
			}
			return childResult(ctx, s.ex.Cause, res, err)
		}}, req)
	if st.Effect != flow.Proceed {
		return llm.ReviewResult{}, stop(st)
	}
	return st.Value, nil
}

// ExtractIdeas satisface openended.Steps con el paso extract_ideas: agotado, se degrada
// (la corrección sigue con la respuesta cruda); servicio o apagado, para.
func (s modelSteps) ExtractIdeas(ctx context.Context, req llm.ExtractIdeasRequest) ([]string, bool, error) {
	st := flow.Run(ctx, s.eng, Kind, flow.StepFunc[llm.ExtractIdeasRequest, []string]{K: StepExtractIdeas,
		Fn: func(ctx context.Context, in llm.ExtractIdeasRequest, _ flow.Attempt) flow.Result[[]string] {
			ideas, err := s.prov.ExtractIdeas(ctx, in)
			return childResult(ctx, s.ex.Cause, ideas, err)
		}}, req)
	switch st.Effect {
	case flow.Proceed:
		return st.Value, false, nil
	case flow.DegradeStep:
		s.log.Warn("extracción de ideas degradada", "answer_id", s.prov.answerID,
			"reason", string(st.Reason), "error", errText(st.Err))
		return nil, true, nil
	default:
		return nil, false, stop(st)
	}
}

// CheckCriterion satisface openended.Steps con el paso check_criterion.
func (s modelSteps) CheckCriterion(ctx context.Context, req llm.CriterionCheckRequest) (llm.ReviewResult, error) {
	st := flow.Run(ctx, s.eng, Kind, flow.StepFunc[llm.CriterionCheckRequest, llm.ReviewResult]{K: StepCheckCriterion,
		Fn: func(ctx context.Context, in llm.CriterionCheckRequest, at flow.Attempt) flow.Result[llm.ReviewResult] {
			s.retryNote(StepCheckCriterion, at)
			in.Temperature = at.Temperature
			res, err := s.prov.CheckCriterion(ctx, in)
			if err == nil {
				res, err = llm.ValidateVerdictWith(res, llm.CriterionVerdictSchema, llm.BinaryVerdicts)
			}
			return childResult(ctx, s.ex.Cause, res, err)
		}}, req)
	if st.Effect != flow.Proceed {
		return llm.ReviewResult{}, stop(st)
	}
	return st.Value, nil
}

// resolveAnswer revisa una respuesta y mide lo que costó. Una en blanco se resuelve por
// regla, sin modelo. Si no, elige el carril, revalida el veredicto y escala los puntos.
// Devuelve el desenlace del motor si la respuesta paró.
func resolveAnswer(ctx context.Context, eng *flow.Engine, ex Executor, ans m2m.PendingAnswer, log logger.Logger) (answerOutcome, *flow.ChildEnd) {
	start := time.Now()
	prov := newMeteredProvider(ex.Provider, log, ans.AnswerID)
	out, end := resolveUnmetered(ctx, modelSteps{eng: eng, ex: ex, prov: prov, log: log}, ans, log)
	out.LLMCalls = prov.calls
	out.Duration = time.Since(start)
	return out, end
}

func resolveUnmetered(ctx context.Context, steps modelSteps, ans m2m.PendingAnswer, log logger.Logger) (answerOutcome, *flow.ChildEnd) {
	if isBlankAnswer(ans.StudentAnswer, referenceAnswer(ans)) {
		return answerOutcome{ReviewLaneResult: ReviewLaneResult{
			Result:      llm.ReviewResult{Verdict: llm.VerdictIncorrect, Score: 0, Feedback: blankAnswerFeedback},
			BlankByRule: true,
			Lane:        ReviewLaneBlankRule,
		}}, nil
	}

	result, lane, err := reviewOne(ctx, steps, ans, log)
	out := answerOutcome{ReviewLaneResult: ReviewLaneResult{Result: result, Lane: lane}, stopErr: err}
	if err != nil {
		var se *StopError
		if errors.As(err, &se) {
			out.stopErr = se.Err
			return out, &se.End
		}
		// A lane error that is not a step stop is a bug of the lane, not of the answer.
		return out, &flow.ChildEnd{State: flow.ChildFlowFailed, Step: StepReviewAnswer, Reason: flow.ReasonInvalidResult}
	}
	result.Verdict = llm.Verdict(strings.ToLower(strings.TrimSpace(string(result.Verdict))))
	if err := validateVerdict(ans.QuestionType, result.Verdict); err != nil {
		out.Result, out.stopErr = result, err
		return out, &flow.ChildEnd{State: flow.ChildWaiting, Step: StepReviewAnswer, Cause: flow.CauseQuality,
			Reason: flow.Reason(string(StepReviewAnswer) + "_" + string(flow.CauseQuality))}
	}
	result.Feedback = capFeedback(result.Feedback)
	out.Result = result
	out.Points = scaledPoints(result.Score, ans.Points)
	return out, nil
}

// reviewOne elige el carril según el prep (plan 042 F3c) y revisa: corta con prep de
// lista ⇒ carril triturado (match determinista + pares); larga con criterios ⇒ uno por
// criterio; si no, juicio global (con el prompt enriquecido por el prep o el
// answer_spec). Devuelve el carril también cuando para.
func reviewOne(ctx context.Context, steps modelSteps, ans m2m.PendingAnswer, log logger.Logger) (llm.ReviewResult, ReviewLane, error) {
	prep := parsePrep(log, ans)

	req := llm.ReviewRequest{
		QuestionType:   ans.QuestionType,
		QuestionText:   ans.QuestionText,
		ExpectedAnswer: ans.ExpectedAnswer,
		Rubric:         ans.Rubric,
		StudentAnswer:  ans.StudentAnswer,
		Language:       reviewLanguage,
	}

	if ans.QuestionType == llm.QuestionTypeShortAnswer && prep != nil {
		if prep.ContentKind == questionprep.ContentKindList {
			log.Info("short_answer con prep list: carril triturado (match determinista + pares)",
				"answer_id", ans.AnswerID, "items", len(prep.Items))
			res, err := shortanswer.Grade(ctx, steps, shortanswer.GradeInput{
				QuestionText:  ans.QuestionText,
				StudentAnswer: ans.StudentAnswer,
				Items:         prep.Items,
				ItemsVerbatim: prep.ItemsVerbatim,
				Language:      reviewLanguage,
			})
			return res, ReviewLaneList, err
		}
		req.ExpectedAnswer = enrichExpectedWithPrep(ans.ExpectedAnswer, prep)
	}
	if ans.QuestionType == llm.QuestionTypeShortAnswer {
		req.AnswerSpec = parseAnswerSpec(log, ans)
	}

	if ans.QuestionType == questionprep.QuestionTypeOpenEnded && prep != nil {
		criteria := nonBlankCriteria(prep.Criteria)
		if len(criteria) > 0 {
			log.Info("open_ended con prep criteria: carril por criterios (una llamada por criterio)",
				"answer_id", ans.AnswerID, "criteria", len(criteria))
			res, err := openended.Grade(ctx, steps, openended.GradeInput{
				QuestionText:   ans.QuestionText,
				ExpectedAnswer: ans.ExpectedAnswer,
				StudentAnswer:  ans.StudentAnswer,
				Criteria:       criteria,
				Language:       reviewLanguage,
				Logger:         log,
			})
			return res, ReviewLaneCriteria, err
		}
		req.Prep = &llm.ReviewPrep{
			QuestionIntent: prep.QuestionIntent,
			MainIdeas:      prep.MainIdeas,
			SecondaryIdeas: prep.SecondaryIdeas,
			ValidVariants:  prep.ValidVariants,
		}
	}

	log.Info("revisión por juicio global", "answer_id", ans.AnswerID)
	res, err := steps.reviewAnswer(ctx, req)
	if err != nil {
		return res, ReviewLaneGlobal, err
	}
	// El número no es el del modelo: sale del veredicto (P8).
	res.Score = verdictFraction(res.Verdict)
	return res, ReviewLaneGlobal, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// writeIn es lo que escribe write_review: la revisión de una respuesta.
type writeIn struct {
	answerID string
	review   m2m.AnswerReviewRequest
}

// runChild revisa una respuesta pendiente y escribe su revisión. Una respuesta que el
// modelo no pudo corregir acaba en espera de la docente; el registro (write_mark) la
// marca antes de pasar a la siguiente.
func (f *Flow) runChild(ex Executor, attemptID string) func(context.Context, m2m.PendingAnswer) flow.ChildEnd {
	return func(ctx context.Context, ans m2m.PendingAnswer) flow.ChildEnd {
		out, end := resolveAnswer(ctx, f.eng, ex, ans, f.log)
		if end != nil {
			f.log.Warn("la IA no pudo corregir la respuesta",
				append([]any{"attempt_id", attemptID, "answer_id", ans.AnswerID, "question_type", ans.QuestionType,
					"step", string(end.Step), "cause", string(end.Cause), "reason", string(end.Reason),
					"motivo", errText(out.stopErr)}, reviewLogFields(out.ReviewLaneResult, ex.Provider.Name())...)...)
			return *end
		}

		st := flow.Run(ctx, f.eng, Kind, flow.StepFunc[writeIn, bool]{K: StepWriteReview,
			Fn: func(ctx context.Context, in writeIn, _ flow.Attempt) flow.Result[bool] {
				_, err := f.learning.PostAnswerReview(ctx, attemptID, in.answerID, in.review)
				if errors.Is(err, m2m.ErrAnswerNotReviewable) {
					return flow.Pass(false)
				}
				return childResult(ctx, f.edges, true, err)
			}}, writeIn{answerID: ans.AnswerID, review: m2m.AnswerReviewRequest{
			PointsAwarded: out.Points,
			Feedback:      out.Result.Feedback,
		}})
		if st.Effect != flow.Proceed {
			end := stop(st).End
			f.log.Warn("no se pudo escribir la revisión de la respuesta", "attempt_id", attemptID,
				"answer_id", ans.AnswerID, "reason", string(end.Reason), "motivo", errText(st.Err))
			return end
		}
		if !st.Value {
			// Manda la docente (menor 2): ya calificó la respuesta; se da por hecha.
			f.log.Info("la docente ya calificó la respuesta, no se escribe la de la IA",
				"attempt_id", attemptID, "answer_id", ans.AnswerID)
			return flow.ChildEnd{State: flow.ChildDone}
		}
		f.log.Info("answer revisada por LLM", append([]any{
			"attempt_id", attemptID,
			"answer_id", ans.AnswerID,
			"question_type", ans.QuestionType,
			"verdict", string(out.Result.Verdict),
			"score", out.Result.Score,
			"points_awarded", out.Points,
			"en_blanco_por_regla", out.BlankByRule,
		}, reviewLogFields(out.ReviewLaneResult, ex.Provider.Name())...)...)
		return flow.ChildEnd{State: flow.ChildDone}
	}
}

// markStep es el registro del hijo (write_mark): escribe la marca solo de una respuesta
// que va a la docente (en espera; también fallida, por defensa) y deja su motivo en
// marks. Una respuesta hecha no escribe nada.
func (f *Flow) markStep(attemptID string, marks map[string]string) flow.Step[flow.Ended[m2m.PendingAnswer], struct{}] {
	return flow.StepFunc[flow.Ended[m2m.PendingAnswer], struct{}]{K: StepWriteMark,
		Fn: func(ctx context.Context, in flow.Ended[m2m.PendingAnswer], _ flow.Attempt) flow.Result[struct{}] {
			if in.End.State != flow.ChildWaiting && in.End.State != flow.ChildFailed {
				return flow.Pass(struct{}{})
			}
			reason := string(in.End.Reason)
			if err := f.learning.MarkAnswerReason(ctx, attemptID, in.Child.AnswerID, reason); err != nil {
				return flow.FromError(ctx, f.edges, struct{}{}, err)
			}
			marks[in.Child.AnswerID] = reason
			f.log.Info("respuesta marcada para la docente",
				"attempt_id", attemptID, "answer_id", in.Child.AnswerID, "reason", reason)
			return flow.Pass(struct{}{})
		}}
}
