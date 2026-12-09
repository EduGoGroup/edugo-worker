package m2m

import (
	"context"
	"fmt"
	"net/http"
)

// Closed contract values for pipeline job state and outcome in learning.
const (
	WaitingOnService   = "service"
	JobOutcomeDegraded = "degraded"
)

// updateJobStateRequest is the body of PATCH jobs/{id}/status when the worker
// parks (waiting_on="service") or fails a job with a structured reason code.
type updateJobStateRequest struct {
	Status     string  `json:"status"`
	Phase      int16   `json:"phase"`
	LastError  *string `json:"last_error,omitempty"`
	ReasonCode *string `json:"reason_code,omitempty"`
	WaitingOn  *string `json:"waiting_on,omitempty"`
}

// ParkJob leaves the job in `processing` awaiting external/deferred retry
// (`waiting_on="service"`) with its structured `reason_code`.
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

// FailJob marks the job as `failed` in learning with optional `last_error` and
// `reason_code` fields (omitting empty strings from JSON).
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

// nonEmptyPtr converts an empty *string ("") to nil so omitempty excludes it
// from JSON; learning rejects "" with 400 on pattern/enum fields.
func nonEmptyPtr(p *string) *string {
	if p == nil || *p == "" {
		return nil
	}
	return p
}

// nonEmptyStrPtr returns nil if s is empty, or a pointer to s otherwise.
func nonEmptyStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func strPtr(s string) *string {
	return &s
}
