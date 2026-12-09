package m2m

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrLearningPermanent marca una respuesta 4xx de learning (salvo 408/429): la
// request está malformada o no aplica (p.ej. answer/attempt inexistente, scope
// insuficiente). Reintentar no la arregla; el clasificador de retry (retry.go) la
// trata como permanente. El resto de fallos (5xx, red, timeout, 408/429) son
// transitorios y se devuelven sin envolver con este sentinel.
var ErrLearningPermanent = errors.New("learning respondió error permanente (4xx)")

// ErrClaimConflict marca un 409 de POST claim: el intento NO es reclamable por la
// IA. Funde las dos causas de learning, que viajan en el cuerpo del error:
// ATTEMPT_NOT_PENDING_REVIEW (ya lo completó el profesor) y AI_REVIEW_CLAIM_ACTIVE
// (candado vigente <10min, de otra entrega o el propio si no se pudo liberar). No es
// un fallo: el worker DEBE ABSTENERSE (log con la causa y ACK). El clasificador de
// retry no lo ve porque el processor lo convierte en ACK. Ver contrato del candado
// en el plan 040 F4.
var ErrClaimConflict = errors.New("intento no reclamable por la IA (candado ajeno vigente o ya completado)")

// ErrAnswerNotReviewable marca el 409 ATTEMPT_ANSWER_NOT_REVIEWABLE de la escritura de
// la IA: la docente ya calificó la respuesta (o su tipo no lo corrige la IA). Manda la
// docente: el flujo da la respuesta por hecha sin escribir. Envuelve ErrLearningPermanent.
var ErrAnswerNotReviewable = fmt.Errorf("%w: la respuesta ya no la revisa la IA", ErrLearningPermanent)

// ErrPointsOutOfRange marca el 400 INVALID_POINTS_AWARDED de la escritura: los puntos que
// propuso el modelo no caben en la pregunta. Envuelve ErrLearningPermanent.
var ErrPointsOutOfRange = fmt.Errorf("%w: puntos fuera de rango", ErrLearningPermanent)

// Códigos del cuerpo de error de learning que tienen centinela propio.
const (
	codeAnswerNotReviewable = "ATTEMPT_ANSWER_NOT_REVIEWABLE"
	codeInvalidPoints       = "INVALID_POINTS_AWARDED"
)

// Rutas de los endpoints M2M en learning (plan 040 F2/F4). Base = api_learning.base_url.
const (
	pendingAnswersPathFmt  = "/api/v1/internal/attempts/%s/answers?review=pending"
	answerReviewPathFmt    = "/api/v1/internal/attempts/%s/answers/%s/review"
	answerMarkPathFmt      = "/api/v1/internal/attempts/%s/answers/%s/ai-review-reason"
	finalizeAttemptPathFmt = "/api/v1/internal/attempts/%s/finalize"
	claimPathFmt           = "/api/v1/internal/attempts/%s/claim"
	releaseClaimPathFmt    = "/api/v1/internal/attempts/%s/release-claim"
)

// PendingAnswer es una respuesta pendiente de revisión asistida (solo open_ended,
// según el contrato M2M) con todo lo que el LLM necesita para corregir.
type PendingAnswer struct {
	AnswerID       string  `json:"answer_id"`
	QuestionID     string  `json:"question_id"`
	QuestionType   string  `json:"question_type"`
	QuestionText   string  `json:"question_text"`
	Rubric         string  `json:"rubric"`
	ExpectedAnswer string  `json:"expected_answer"`
	StudentAnswer  string  `json:"student_answer"`
	Points         float64 `json:"points"`

	// LLMPrep es el artefacto de preparación (JSON crudo del contrato llm_prep v1,
	// plan 042) de la pregunta. Presente SOLO si el prep de esa pregunta está ready
	// (learning lo añade por answer); ausente (omitempty) cuando la pregunta no tiene
	// prep. El carril de corrección degrada al flujo global sin él (D-042.10 §4).
	LLMPrep json.RawMessage `json:"llm_prep,omitempty"`

	// AnswerSpec son las alternativas y las reglas de la corta (answer_spec, ADR 0049),
	// en su forma canónica. Ausente sin spec. Lo lee el prompt global de la corta
	// (HU-INF.5); learning lo sirve desde la HU-INF.2.
	AnswerSpec json.RawMessage `json:"answer_spec,omitempty"`

	// AIReviewReason es la marca de una respuesta que la IA ya no corrige: el motivo
	// del motor (`review_answer_quality`, `check_criterion_time`…). Vacía si no tiene
	// marca. El flujo de revisión salta las marcadas (AR-WORKER.1, HU-WORKER.2).
	AIReviewReason string `json:"ai_review_reason,omitempty"`
}

// PendingAnswersResponse es la respuesta de GET answers?review=pending. Answers
// puede venir vacío (nada pendiente o revisión ya aplicada por un redelivery).
type PendingAnswersResponse struct {
	AttemptID    string          `json:"attempt_id"`
	AssessmentID string          `json:"assessment_id"`
	SchoolID     string          `json:"school_id"`
	Status       string          `json:"status"`
	Answers      []PendingAnswer `json:"answers"`
}

// AnswerReviewRequest es el body de POST answers/{answerID}/review. Idempotente
// (upsert) del lado de learning: reintentar es seguro.
type AnswerReviewRequest struct {
	PointsAwarded float64 `json:"points_awarded"`
	Feedback      string  `json:"feedback"`
}

// AnswerReviewResponse es la respuesta de POST review.
type AnswerReviewResponse struct {
	AnswerID     string `json:"answer_id"`
	ReviewStatus string `json:"review_status"`
}

// FinalizeResponse es la respuesta de POST finalize. Si el attempt ya estaba
// completed, learning devuelve 200 no-op (idempotente).
type FinalizeResponse struct {
	AttemptID string `json:"attempt_id"`
	Status    string `json:"status"`
}

// LearningClient es el cliente M2M hacia edugo-api-learning para el carril de
// revisión asistida (plan 040 F2). Autentica con un service JWT propio (audience
// edugo-api-learning, scope attempts.review). Seguro para uso concurrente (el
// http.Client lo es).
type LearningClient struct {
	baseURL       string
	httpClient    *http.Client
	tokenProvider TokenProvider
}

// LearningClientConfig configura el cliente.
type LearningClientConfig struct {
	// BaseURL de learning (ej. http://localhost:8065).
	BaseURL string
	// Timeout de la request HTTP (default 5s).
	Timeout time.Duration
	// TokenProvider firma/obtiene el service JWT (audience edugo-api-learning,
	// scope attempts.review).
	TokenProvider TokenProvider
}

// NewLearningClient construye el cliente.
func NewLearningClient(cfg LearningClientConfig) *LearningClient {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &LearningClient{
		baseURL:       strings.TrimRight(cfg.BaseURL, "/"),
		httpClient:    &http.Client{Timeout: timeout},
		tokenProvider: cfg.TokenProvider,
	}
}

// GetPendingAnswers lee las respuestas pendientes de revisión de un intento.
func (c *LearningClient) GetPendingAnswers(ctx context.Context, attemptID string) (PendingAnswersResponse, error) {
	if attemptID == "" {
		return PendingAnswersResponse{}, fmt.Errorf("attempt_id vacío")
	}
	url := c.baseURL + fmt.Sprintf(pendingAnswersPathFmt, attemptID)

	var out PendingAnswersResponse
	if err := c.do(ctx, http.MethodGet, url, nil, &out); err != nil {
		return PendingAnswersResponse{}, err
	}
	return out, nil
}

// PostAnswerReview escribe la corrección (puntaje + feedback) de una respuesta.
// Idempotente del lado de learning: reintentar tras un fallo posterior es seguro.
func (c *LearningClient) PostAnswerReview(ctx context.Context, attemptID, answerID string, review AnswerReviewRequest) (AnswerReviewResponse, error) {
	if attemptID == "" || answerID == "" {
		return AnswerReviewResponse{}, fmt.Errorf("attempt_id/answer_id vacío")
	}
	url := c.baseURL + fmt.Sprintf(answerReviewPathFmt, attemptID, answerID)

	var out AnswerReviewResponse
	if err := c.do(ctx, http.MethodPost, url, review, &out); err != nil {
		return AnswerReviewResponse{}, err
	}
	return out, nil
}

// MarkAnswerReason marca una respuesta pendiente con el motivo por el que la IA la deja
// para la docente (204). 404: la respuesta no es del intento; 409: ya no está pending.
// Ambos son ErrLearningPermanent.
func (c *LearningClient) MarkAnswerReason(ctx context.Context, attemptID, answerID, reasonCode string) error {
	if attemptID == "" || answerID == "" {
		return fmt.Errorf("attempt_id/answer_id vacío")
	}
	url := c.baseURL + fmt.Sprintf(answerMarkPathFmt, attemptID, answerID)
	return c.do(ctx, http.MethodPost, url, answerMarkRequest{ReasonCode: reasonCode}, nil)
}

type answerMarkRequest struct {
	ReasonCode string `json:"reason_code"`
}

// FinalizeAttempt cierra la revisión del intento (flow direct). Idempotente: si ya
// estaba completed, learning devuelve 200 no-op.
func (c *LearningClient) FinalizeAttempt(ctx context.Context, attemptID string) (FinalizeResponse, error) {
	if attemptID == "" {
		return FinalizeResponse{}, fmt.Errorf("attempt_id vacío")
	}
	url := c.baseURL + fmt.Sprintf(finalizeAttemptPathFmt, attemptID)

	var out FinalizeResponse
	if err := c.do(ctx, http.MethodPost, url, struct{}{}, &out); err != nil {
		return FinalizeResponse{}, err
	}
	return out, nil
}

// Claim reclama el intento para la revisión asistida por IA (candado con
// vencimiento del contrato del plan 040 F4). Semántica de estado:
//   - 200/2xx → reclamado (el intento queda tomado por la IA); nil.
//   - 409     → ErrClaimConflict: intento ya completado por el profe o candado
//     ajeno vigente; el caller DEBE abstenerse (no es error fatal).
//   - 404 y otros 4xx (salvo 408/429) → ErrLearningPermanent (permanente).
//   - 5xx / red / timeout / 408 / 429 → error transitorio (reintentable).
func (c *LearningClient) Claim(ctx context.Context, attemptID string) error {
	if attemptID == "" {
		return fmt.Errorf("attempt_id vacío")
	}
	url := c.baseURL + fmt.Sprintf(claimPathFmt, attemptID)

	status, body, err := c.postStatus(ctx, url)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusConflict:
		return fmt.Errorf("%w: %s", ErrClaimConflict, strings.TrimSpace(string(body)))
	case status >= 400 && status < 500 &&
		status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
		return fmt.Errorf("%w: claim status %d: %s", ErrLearningPermanent, status, strings.TrimSpace(string(body)))
	default:
		return fmt.Errorf("claim returned status %d: %s", status, strings.TrimSpace(string(body)))
	}
}

// ReleaseClaim libera el candado del intento (idempotente). El worker lo llama en
// toda salida que NO finaliza: al terminar su lote del flujo teacher / short_answer
// y en cada salida con error, para que el reintento pueda reclamar (bug 0138). Un
// 404/409 aquí NO es fatal: el candado ya no existe o expiró por TTL, así que se
// trata como no-op. El resto de 4xx (salvo 408/429) es permanente; 5xx/red/timeout
// es transitorio.
func (c *LearningClient) ReleaseClaim(ctx context.Context, attemptID string) error {
	if attemptID == "" {
		return fmt.Errorf("attempt_id vacío")
	}
	url := c.baseURL + fmt.Sprintf(releaseClaimPathFmt, attemptID)

	status, body, err := c.postStatus(ctx, url)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300,
		status == http.StatusNotFound, status == http.StatusConflict:
		// Idempotente: candado liberado, ya inexistente o expirado → no-op.
		return nil
	case status >= 400 && status < 500 &&
		status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
		return fmt.Errorf("%w: release-claim status %d: %s", ErrLearningPermanent, status, strings.TrimSpace(string(body)))
	default:
		return fmt.Errorf("release-claim returned status %d: %s", status, strings.TrimSpace(string(body)))
	}
}

// postStatus ejecuta un POST M2M autenticado SIN cuerpo y devuelve el código de
// estado y el cuerpo crudo, sin clasificar. Lo usan Claim/ReleaseClaim, que tienen
// semántica de estado propia (409 no es un error genérico). NUNCA loguea el token.
func (c *LearningClient) postStatus(ctx context.Context, url string) (int, []byte, error) {
	token, err := c.tokenProvider.Token()
	if err != nil {
		return 0, nil, fmt.Errorf("obtaining service token: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("creating learning request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return 0, nil, fmt.Errorf("learning request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("reading learning response: %w", err)
	}
	return resp.StatusCode, respBody, nil
}

// do ejecuta una request M2M autenticada y decodifica la respuesta JSON. Clasifica
// el estado: 2xx OK; 4xx (salvo 408/429) → ErrLearningPermanent; resto → error
// transitorio (sin sentinel). NUNCA loguea el token.
func (c *LearningClient) do(ctx context.Context, method, url string, body any, out any) error {
	token, err := c.tokenProvider.Token()
	if err != nil {
		return fmt.Errorf("obtaining service token: %w", err)
	}

	var reader io.Reader
	if body != nil {
		bodyBytes, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshaling learning request: %w", err)
		}
		reader = bytes.NewReader(bodyBytes)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return fmt.Errorf("creating learning request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/json")
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("learning request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading learning response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("learning returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
		// 4xx salvo 408 (timeout) y 429 (rate limit) es permanente: reintentar no lo
		// arregla. El resto (5xx, 408, 429) es transitorio.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 &&
			resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			return fmt.Errorf("%w: %s", permanentSentinel(resp.StatusCode, respBody), msg)
		}
		return errors.New(msg)
	}

	if out != nil {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("parsing learning response: %w", err)
		}
	}
	return nil
}

// permanentSentinel elige el centinela de un 4xx por el código del cuerpo de learning
// (`{"code":…}`), no por el texto.
func permanentSentinel(status int, body []byte) error {
	var e struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ErrLearningPermanent
	}
	switch {
	case status == http.StatusConflict && e.Code == codeAnswerNotReviewable:
		return ErrAnswerNotReviewable
	case status == http.StatusBadRequest && e.Code == codeInvalidPoints:
		return ErrPointsOutOfRange
	}
	return ErrLearningPermanent
}
