package material

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
)

// TestFlow_PageRangeErrorsCloseTheJob: each page range error closes the job once,
// with its own reason and sentence, without retrying and without pdf_unreadable_*.
func TestFlow_PageRangeErrorsCloseTheJob(t *testing.T) {
	cases := []struct {
		name       string
		from, to   *int
		err        error
		wantReason string
		wantError  string
	}{
		{
			name:       "page_from mayor que el total",
			from:       intPtr(7),
			err:        fmt.Errorf("%w: página 7 de 6", pdf.ErrPageRangeOutOfDocument),
			wantReason: "page_range_out_of_document",
			wantError:  "El rango de páginas pedido empieza después del final del documento.",
		},
		{
			name:       "rango sin texto",
			from:       intPtr(2),
			to:         intPtr(3),
			err:        pdf.ErrPageRangeWithoutText,
			wantReason: "page_range_without_text",
			wantError:  "Las páginas pedidas no tienen texto que se pueda leer.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			h.store.job.PageFrom, h.store.job.PageTo = tc.from, tc.to
			h.extract.err = tc.err

			if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
				t.Fatalf("un rango que no se puede analizar cierra el job y devuelve nil: %v", err)
			}
			if n := h.extract.callCount(); n != 1 {
				t.Fatalf("sin reintento: el extractor corrió %d veces", n)
			}
			if len(h.store.failCalls) != 1 {
				t.Fatalf("debía llamar FailJob una vez, got %d", len(h.store.failCalls))
			}
			fc := h.store.failCalls[0]
			if fc.phase != 0 {
				t.Fatalf("phase = %d, quiero 0", fc.phase)
			}
			if fc.reasonCode == nil || *fc.reasonCode != tc.wantReason {
				t.Fatalf("reason_code = %v, quiero %s", fc.reasonCode, tc.wantReason)
			}
			if fc.lastError != tc.wantError {
				t.Fatalf("last_error = %q, quiero %q", fc.lastError, tc.wantError)
			}
			t.Logf("reason_code=%s last_error=%q", *fc.reasonCode, fc.lastError)
			if len(h.store.parkCalls) != 0 || h.store.saveChunksCalls != 0 {
				t.Fatalf("no debía aparcar ni guardar trozos: park=%+v save=%d", h.store.parkCalls, h.store.saveChunksCalls)
			}
		})
	}
}

func TestFlow_PageRangeFailureOnlyForRangeErrors(t *testing.T) {
	for _, err := range []error{pdf.ErrPDFScanned, pdf.ErrPDFEmpty, pdf.ErrPDFCorrupt, nil} {
		if _, _, ok := pageRangeFailure(err); ok {
			t.Fatalf("%v no es un error de rango", err)
		}
	}
}

func TestSpec_DeclaresPageRangeReasons(t *testing.T) {
	reasons := newTestHarness(t).engine.Reasons()
	for _, want := range []flow.Reason{ReasonPageRangeOutOfDocument, ReasonPageRangeWithoutText} {
		if !slices.Contains(Spec().Reasons, want) {
			t.Fatalf("Spec() no declara %q", want)
		}
		if !slices.Contains(reasons, want) {
			t.Fatalf("Engine.Reasons() no contiene %q", want)
		}
	}
	if string(ReasonPageRangeOutOfDocument) != "page_range_out_of_document" || string(ReasonPageRangeWithoutText) != "page_range_without_text" {
		t.Fatalf("los códigos son contrato con learning: %q, %q", ReasonPageRangeOutOfDocument, ReasonPageRangeWithoutText)
	}
}

// TestFlow_Phase0PagesMismatchSavesChunksWithoutPages: pages that do not match the
// text never fail the job; the chunks are the ones of Split, saved without pages.
func TestFlow_Phase0PagesMismatchSavesChunksWithoutPages(t *testing.T) {
	h := newTestHarness(t)
	text := "La independencia de Hispanoamérica fue un proceso largo y diverso."
	h.extract.result = &pdf.ExtractionResult{
		Text:  text,
		Pages: []pdf.Page{{Number: 1, Text: "otras palabras que no son las del texto"}},
	}

	if err := h.flow.Process(context.Background(), eventPayload("job-1", "mat-1", "school-1")); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(h.store.failCalls) != 0 || len(h.store.parkCalls) != 0 {
		t.Fatalf("no debía cerrar ni aparcar el job: fail=%+v park=%+v", h.store.failCalls, h.store.parkCalls)
	}
	if len(h.store.savedChunks) != 1 {
		t.Fatalf("trozos guardados = %d, quiero 1", len(h.store.savedChunks))
	}
	got := h.store.savedChunks[0]
	if got.ChunkText != text || got.PageFrom != 0 || got.PageTo != 0 {
		t.Fatalf("el trozo debía guardarse entero y sin páginas: %+v", got)
	}
}
