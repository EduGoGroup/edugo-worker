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

// reviewLanguage is the language of the review prompts.
const reviewLanguage = "es"

// answerOutcome is the review of an answer together with the last error of the step that stopped it.
type answerOutcome struct {
	ReviewLaneResult
	stopErr error
}

// modelSteps makes the model calls of ONE answer as engine steps. No model step returns
// Fatal: a provider 4xx (data) spends its attempts and the answer goes to the teacher,
// never to ChildFailed.
type modelSteps struct {
	eng  *flow.Engine
	ex   Executor
	prov *meteredProvider
	log  logger.Logger
}

// childResult turns the response of a child step's call into the result of an attempt:
// data is retried like any other cause, so once attempts run out the answer goes to the
// teacher (the §2 table has no «child: failed»).
func childResult[T any](ctx context.Context, tr flow.Translator, v T, err error) flow.Result[T] {
	r := flow.FromError(ctx, tr, v, err)
	if r.Outcome == flow.Fatal {
		return flow.Retry[T](r.Cause, r.Err)
	}
	return r
}

// retryNote states in the log that the API retry does not carry its own temperature: the
// paid provider never sent it, so it repeats the same request.
func (s modelSteps) retryNote(step flow.StepKind, at flow.Attempt) {
	if at.N > 1 && s.ex.Mode == modeAPI {
		s.log.Info("reintento por API sin temperatura propia (el proveedor no la envía)",
			"answer_id", s.prov.answerID, "step", string(step), "try", at.N)
	}
}

// stop turns a step that did not proceed into the stop of the answer.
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

// JudgePair satisfies shortanswer.PairJudge with the judge_pair step.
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

// ExtractIdeas satisfies openended.Steps with the extract_ideas step: once exhausted it
// degrades (grading continues with the raw answer); on service or shutdown, it stops.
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

// CheckCriterion satisfies openended.Steps with the check_criterion step.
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

// resolveAnswer reviews an answer and measures what it cost. A blank one is resolved by
// rule, without the model. Otherwise it picks the lane, revalidates the verdict and
// scales the points. It returns the engine's outcome if the answer stopped.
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

// reviewOne picks the lane according to the prep (plan 042 F3c) and reviews: short with a
// list prep ⇒ shredded lane (deterministic match + pairs); long with criteria ⇒ one per
// criterion; otherwise global judgment (with the prompt enriched by the prep or the
// answer_spec). It returns the lane also when it stops.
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
	// The number is not the model's: it comes from the verdict (P8).
	res.Score = verdictFraction(res.Verdict)
	return res, ReviewLaneGlobal, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// writeIn is what write_review writes: the review of an answer.
type writeIn struct {
	answerID string
	review   m2m.AnswerReviewRequest
}

// runChild reviews a pending answer and writes its review. An answer the model could not
// grade ends up waiting for the teacher; the record step (write_mark) marks it before
// moving on to the next one.
func (f *Flow) runChild(ex Executor, attemptID string) func(context.Context, m2m.PendingAnswer) flow.ChildEnd {
	return func(ctx context.Context, ans m2m.PendingAnswer) flow.ChildEnd {
		out, end := resolveAnswer(ctx, f.eng, ex, ans, f.log)
		if end != nil {
			f.log.Warn("la IA no pudo corregir la respuesta",
				append([]any{"attempt_id", attemptID, "answer_id", ans.AnswerID, "question_type", ans.QuestionType,
					"step", string(end.Step), "cause", string(end.Cause), "reason", string(end.Reason),
					"motivo", errText(out.stopErr)}, reviewLogFields(out.ReviewLaneResult, ex.Provider.Name())...)...)
			return finalEnd(*end)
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
			return finalEnd(end)
		}
		if !st.Value {
			// The teacher wins (minor 2): the answer is already graded, so it counts as done.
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

// finalEnd keeps a child's ending inside the two the review closes: done, or waiting for
// the teacher (with its mark). ChildFailed and ChildDegraded only come from a policy
// overlay that gives a child step on_exhausted child: failed|degraded (childResult closes
// the Fatal path): the answer would be left with neither review nor mark, so the flow
// fails with the step's cause and reason instead.
func finalEnd(end flow.ChildEnd) flow.ChildEnd {
	if end.State == flow.ChildFailed || end.State == flow.ChildDegraded {
		end.State = flow.ChildFlowFailed
	}
	return end
}

// markStep is the child's record step (write_mark): it writes the mark only for an answer
// that goes to the teacher (ChildWaiting) and leaves its reason in marks. A finished
// answer writes nothing.
func (f *Flow) markStep(attemptID string, marks map[string]string) flow.Step[flow.Ended[m2m.PendingAnswer], struct{}] {
	return flow.StepFunc[flow.Ended[m2m.PendingAnswer], struct{}]{K: StepWriteMark,
		Fn: func(ctx context.Context, in flow.Ended[m2m.PendingAnswer], _ flow.Attempt) flow.Result[struct{}] {
			if in.End.State != flow.ChildWaiting {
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
