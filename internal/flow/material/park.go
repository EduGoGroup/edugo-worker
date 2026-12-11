package material

import (
	"context"
	"errors"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

const (
	jobReasonPipelineOff   = "La generación con IA está apagada en esta escuela."
	jobReasonUnreadablePDF = "No se pudo leer el PDF."
	jobReasonNoSelected    = "Ninguna pregunta generada pasó los filtros: no hay borrador."
	jobReasonDraftRejected = "El borrador no se pudo guardar."
	jobReasonPermanent     = "No se pudo generar la evaluación."
	jobReasonRangeOutOfDoc = "El rango de páginas pedido empieza después del final del documento."
	jobReasonRangeNoText   = "Las páginas pedidas no tienen texto que se pueda leer."
	jobReasonSeparator     = " · "
	maxJobLastErrorBytes   = 1024
	defaultParkTimeout     = 10 * time.Second
)

type stepFunc[In, Out any] struct {
	kind flow.StepKind
	run  func(ctx context.Context, in In, at flow.Attempt) flow.Result[Out]
}

func (s stepFunc[In, Out]) Kind() flow.StepKind { return s.kind }
func (s stepFunc[In, Out]) Run(ctx context.Context, in In, at flow.Attempt) flow.Result[Out] {
	return s.run(ctx, in, at)
}

type heartbeat struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

func (f *Flow) startHeartbeat(ctx context.Context, jobID string) *heartbeat {
	interval := f.cfg.HeartbeatInterval
	if interval <= 0 {
		return &heartbeat{}
	}
	beatCtx, cancel := context.WithCancel(ctx)
	hb := &heartbeat{cancel: cancel}
	hb.wg.Add(1)
	go func() {
		defer hb.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-beatCtx.Done():
				return
			case <-ticker.C:
				if err := f.cfg.Store.UpdateJobStatus(beatCtx, jobID, "processing", 0, nil); err != nil && beatCtx.Err() == nil {
					f.log().Warn("el latido del job falló (se ignora)", "job_id", jobID, "error", err.Error())
				}
			}
		}
	}()
	return hb
}

func (h *heartbeat) Stop() {
	if h == nil {
		return
	}
	h.once.Do(func() {
		if h.cancel != nil {
			h.cancel()
		}
		h.wg.Wait()
	})
}

func (f *Flow) parkTimeout() time.Duration {
	if f.cfg.ParkTimeout > 0 {
		return f.cfg.ParkTimeout
	}
	return defaultParkTimeout
}

// parkJob stops the heartbeat before parking the job under a detached context.
func (f *Flow) parkJob(ctx context.Context, hb *heartbeat, jobID string, phase int16, reasonCode string) {
	hb.Stop()
	if reasonCode == "" {
		reasonCode = string(flow.ReasonShutdown)
	}
	parkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.parkTimeout())
	defer cancel()
	if err := f.cfg.Store.ParkJob(parkCtx, jobID, phase, reasonCode); err != nil {
		if errors.Is(err, m2m.ErrPipelineConflict) {
			f.log().Info("el job ya estaba cerrado al aparcarlo (409)", "job_id", jobID, "reason_code", reasonCode)
			return
		}
		f.log().Warn("no se pudo registrar el aparcado del job (se ignora)", "job_id", jobID, "phase", phase, "reason_code", reasonCode, "error", err.Error())
		return
	}
	f.log().Info(flow.LogFlowParked, "job_id", jobID, "phase", phase, "reason_code", reasonCode)
}

// failJob stops the heartbeat before marking the job failed under a detached context.
func (f *Flow) failJob(ctx context.Context, hb *heartbeat, jobID string, phase int16, lastError string, reasonCode *string) {
	hb.Stop()
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.parkTimeout())
	defer cancel()
	if err := f.cfg.Store.FailJob(failCtx, jobID, phase, lastError, reasonCode); err != nil {
		if errors.Is(err, m2m.ErrPipelineConflict) {
			f.log().Info("el job ya estaba cerrado al marcarlo failed (409)", "job_id", jobID)
			return
		}
		f.log().Warn("no se pudo marcar el job como failed (best-effort)", "job_id", jobID, "phase", phase, "error", err.Error())
	}
}

func (f *Flow) settleFailure(ctx context.Context, hb *heartbeat, jobID string, phase int16, step flow.StepKind, effect flow.Effect, reason flow.Reason, err error) {
	if effect == flow.ParkFlow {
		f.parkJob(ctx, hb, jobID, phase, string(reason))
		return
	}
	rc := string(reason)
	f.failJob(ctx, hb, jobID, phase, composeFailureMessage(step, reason, err), &rc)
}

func composeFailureMessage(step flow.StepKind, reason flow.Reason, err error) string {
	base := jobReasonPermanent
	switch {
	case reason == ReasonNoSelected || errors.Is(err, m2m.ErrNoSelectedCandidates):
		base = jobReasonNoSelected
	case step == StepFetchPDF || step == StepExtractChunks:
		base = jobReasonUnreadablePDF
	case step == StepDeliver:
		base = jobReasonDraftRejected
	}
	if err == nil {
		return truncateUTF8(base, maxJobLastErrorBytes)
	}
	return truncateUTF8(base+jobReasonSeparator+err.Error(), maxJobLastErrorBytes)
}

func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
