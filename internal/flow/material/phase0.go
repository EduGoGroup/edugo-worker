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

// pageRangeOf turns the job's requested range (nil = open end) into the extractor's.
func pageRangeOf(job *m2m.PipelineJob) pdf.PageRange {
	var r pdf.PageRange
	if job.PageFrom != nil {
		r.From = *job.PageFrom
	}
	if job.PageTo != nil {
		r.To = *job.PageTo
	}
	return r
}

// pageRangeFailure maps the extractor's page range errors to the flow's own reason
// and the sentence for the teacher. They close the job directly: they are not an
// unreadable PDF and retrying cannot fix them.
func pageRangeFailure(err error) (flow.Reason, string, bool) {
	switch {
	case errors.Is(err, pdf.ErrPageRangeOutOfDocument):
		return ReasonPageRangeOutOfDocument, jobReasonRangeOutOfDoc, true
	case errors.Is(err, pdf.ErrPageRangeWithoutText):
		return ReasonPageRangeWithoutText, jobReasonRangeNoText, true
	default:
		return "", "", false
	}
}

// toChunkPages converts the extractor's pages into the chunker's.
func toChunkPages(pages []pdf.Page) []chunking.Page {
	out := make([]chunking.Page, len(pages))
	for i, p := range pages {
		out[i] = chunking.Page{Number: p.Number, Text: p.Text}
	}
	return out
}

// runPhase0 executes the deterministic phase 0 (fetch_pdf -> extract_chunks -> save_chunks)
// over the job's page range (the zero range is the whole document).
func (f *Flow) runPhase0(ctx context.Context, hb *heartbeat, jobID string, pageRange pdf.PageRange) bool {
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
			extracted, err := f.cfg.Extractor.ExtractWithMetadata(stepCtx, bytes.NewReader(data), pageRange)
			if err != nil {
				return flow.FromError[[]m2m.ChunkInput](stepCtx, f.cfg.PDFCause, nil, err)
			}
			chunks, err := chunking.SplitPages(extracted.Text, toChunkPages(extracted.Pages), f.cfg.ChunkConfig)
			if errors.Is(err, chunking.ErrPagesMismatch) {
				// The pages are an extra over the chunks: a document that was analyzed
				// before must not fail now because its pages cannot be told apart. The
				// chunks are the same ones, saved without pages.
				f.log().Warn("las páginas no casan con el texto; los trozos se guardan sin páginas",
					"job_id", jobID, "error", err.Error())
				chunks, err = chunking.Split(extracted.Text, f.cfg.ChunkConfig), nil
			}
			if err != nil {
				return flow.FromError[[]m2m.ChunkInput](stepCtx, f.cfg.PDFCause, nil, err)
			}
			if len(chunks) == 0 {
				return flow.FromError[[]m2m.ChunkInput](stepCtx, f.cfg.PDFCause, nil, pdf.ErrPDFEmpty)
			}
			inputs := make([]m2m.ChunkInput, len(chunks))
			for i, c := range chunks {
				inputs[i] = m2m.ChunkInput{Seq: c.Seq, ChunkText: c.Text, PageFrom: c.PageFrom, PageTo: c.PageTo}
			}
			return flow.Pass(inputs)
		},
	}, fetchRes.Value)
	if extractRes.Effect != flow.Proceed {
		if reason, sentence, ok := pageRangeFailure(extractRes.Err); ok {
			f.log().Warn("el rango de páginas del job no se puede analizar; el job se cierra",
				"job_id", jobID, "page_from", pageRange.From, "page_to", pageRange.To,
				"reason_code", string(reason), "error", extractRes.Err.Error())
			rc := string(reason)
			f.failJob(ctx, hb, jobID, 0, sentence, &rc)
			return false
		}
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
