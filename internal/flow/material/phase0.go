package material

import (
	"bytes"
	"context"
	"errors"

	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
)

// runPhase0 executes the deterministic phase 0 (fetch_pdf -> extract_chunks -> save_chunks).
func (f *Flow) runPhase0(ctx context.Context, hb *heartbeat, jobID string) bool {
	fetchRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[struct{}, []byte]{
		kind: StepFetchPDF,
		run: func(stepCtx context.Context, _ struct{}, _ flow.Attempt) flow.Result[[]byte] {
			file, err := f.cfg.Store.GetFileURL(stepCtx, jobID)
			if err != nil {
				return flow.FromError[[]byte](stepCtx, f.cfg.LearningCause, nil, err)
			}
			data, err := f.cfg.Download(stepCtx, file.URL, f.cfg.DownloadMaxBytes)
			return flow.FromError(stepCtx, f.cfg.DownloadCause, data, err)
		},
	}, struct{}{})
	if fetchRes.Effect != flow.Proceed {
		f.settleFailure(ctx, hb, jobID, 0, fetchRes.Step, fetchRes.Effect, fetchRes.Reason, fetchRes.Err)
		return false
	}

	extractRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[[]byte, []m2m.ChunkInput]{
		kind: StepExtractChunks,
		run: func(stepCtx context.Context, data []byte, _ flow.Attempt) flow.Result[[]m2m.ChunkInput] {
			extracted, err := f.cfg.Extractor.ExtractWithMetadata(stepCtx, bytes.NewReader(data))
			if err != nil {
				return flow.FromError[[]m2m.ChunkInput](stepCtx, f.cfg.PDFCause, nil, err)
			}
			chunks := chunking.Split(extracted.Text, f.cfg.ChunkConfig)
			if len(chunks) == 0 {
				return flow.FromError[[]m2m.ChunkInput](stepCtx, f.cfg.PDFCause, nil, pdf.ErrPDFEmpty)
			}
			inputs := make([]m2m.ChunkInput, len(chunks))
			for i, c := range chunks {
				inputs[i] = m2m.ChunkInput{Seq: c.Seq, ChunkText: c.Text}
			}
			return flow.Pass(inputs)
		},
	}, fetchRes.Value)
	if extractRes.Effect != flow.Proceed {
		f.settleFailure(ctx, hb, jobID, 0, extractRes.Step, extractRes.Effect, extractRes.Reason, extractRes.Err)
		return false
	}

	inputs := extractRes.Value
	saveRes := flow.Run(ctx, f.cfg.Engine, Kind, stepFunc[[]m2m.ChunkInput, struct{}]{
		kind: StepSaveChunks,
		run: func(stepCtx context.Context, in []m2m.ChunkInput, _ flow.Attempt) flow.Result[struct{}] {
			err := f.cfg.Store.SaveChunks(stepCtx, jobID, in)
			if errors.Is(err, m2m.ErrPipelineConflict) {
				return flow.Pass(struct{}{})
			}
			return flow.FromError(stepCtx, f.cfg.LearningCause, struct{}{}, err)
		},
	}, inputs)
	if saveRes.Effect != flow.Proceed {
		f.settleFailure(ctx, hb, jobID, 0, saveRes.Step, saveRes.Effect, saveRes.Reason, saveRes.Err)
		return false
	}

	f.log().Info("material porcionado y persistido (fase 0)", "job_id", jobID, "chunks", len(inputs))
	return true
}

func totalChunks(counts map[string]int) int {
	total := 0
	for _, n := range counts {
		total += n
	}
	return total
}
