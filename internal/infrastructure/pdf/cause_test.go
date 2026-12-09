package pdf

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

func TestPDFCause_SentinelsAreData(t *testing.T) {
	tr := NewTranslator()
	ctx := context.Background()

	for _, err := range []error{
		ErrPDFEmpty,
		ErrPDFTooLarge,
		ErrPDFCorrupt,
		fmt.Errorf("%w: bad xref", ErrPDFCorrupt),
		ErrPDFScanned,
	} {
		if got := tr.Cause(ctx, err); got != flow.CauseData {
			t.Errorf("%v: se esperaba %q, salió %q", err, flow.CauseData, got)
		}
	}
}

func TestPDFCause_CanceledAndUnknown(t *testing.T) {
	tr := NewTranslator()
	ctx := context.Background()

	if got := tr.Cause(ctx, nil); got != "" {
		t.Fatalf("nil: se esperaba \"\", salió %q", got)
	}
	if got := tr.Cause(ctx, fmt.Errorf("aborted: %w", context.Canceled)); got != "" {
		t.Fatalf("context.Canceled: se esperaba \"\", salió %q", got)
	}
	if got := tr.Cause(ctx, errors.New("error leyendo PDF: fallo de I/O")); got != flow.CauseUnknown {
		t.Fatalf("unknown: se esperaba %q, salió %q", flow.CauseUnknown, got)
	}
}
