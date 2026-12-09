package m2m

import (
	"context"
	"fmt"
	"net/http"
)

// Valores cerrados del contrato de estado/resultado del pipeline en learning.
const (
	WaitingOnService   = "service"
	JobOutcomeDegraded = "degraded"
)

// updateJobStateRequest es el body de PATCH jobs/{id}/status cuando el worker
// aparca (waiting_on="service") o falla el job con motivo estructurado.
type updateJobStateRequest struct {
	Status     string  `json:"status"`
	Phase      int16   `json:"phase"`
	LastError  *string `json:"last_error,omitempty"`
	ReasonCode *string `json:"reason_code,omitempty"`
	WaitingOn  *string `json:"waiting_on,omitempty"`
}

// ParkJob deja el job en `processing` esperando reintento externo/diferido
// (`waiting_on="service"`) con su `reason_code` estructurado.
func (c *LearningPipelineClient) ParkJob(ctx context.Context, jobID string, phase int16, reasonCode string) error {
	if jobID == "" {
		return fmt.Errorf("job_id vacío")
	}
	if reasonCode == "" {
		return fmt.Errorf("reason_code vacío")
	}
	url := c.baseURL + fmt.Sprintf(pipelineJobStatusPathFmt, jobID)
	return c.do(ctx, http.MethodPatch, url, updateJobStateRequest{
		Status:     "processing",
		Phase:      phase,
		ReasonCode: &reasonCode,
		WaitingOn:  strPtr(WaitingOnService),
	}, nil)
}

// FailJob marca el job como `failed` en learning con `last_error` y
// `reason_code` opcionales (omitiendo cadenas vacías en el JSON).
func (c *LearningPipelineClient) FailJob(ctx context.Context, jobID string, phase int16, lastError string, reasonCode *string) error {
	if jobID == "" {
		return fmt.Errorf("job_id vacío")
	}
	url := c.baseURL + fmt.Sprintf(pipelineJobStatusPathFmt, jobID)
	return c.do(ctx, http.MethodPatch, url, updateJobStateRequest{
		Status:     "failed",
		Phase:      phase,
		LastError:  nonEmptyStrPtr(lastError),
		ReasonCode: nonEmptyPtr(reasonCode),
	}, nil)
}

// nonEmptyPtr convierte un *string vacío ("") en nil para que omitempty lo
// excluya del JSON; learning rechaza "" con 400 en campos con patrón/enum.
func nonEmptyPtr(p *string) *string {
	if p == nil || *p == "" {
		return nil
	}
	return p
}

// nonEmptyStrPtr devuelve nil si s es vacío, o un puntero a s en caso contrario.
func nonEmptyStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func strPtr(s string) *string {
	return &s
}
