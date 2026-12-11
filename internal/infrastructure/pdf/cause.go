package pdf

import (
	"context"
	"errors"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

type translator struct{}

// NewTranslator builds a flow.Translator for PDF extraction errors.
func NewTranslator() flow.Translator {
	return translator{}
}

// Cause classifies invalid PDF sentinels (page range ones included) as CauseData, cancellation as "", and the rest as CauseUnknown.
func (translator) Cause(_ context.Context, err error) flow.Cause {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	if errors.Is(err, ErrPDFEmpty) ||
		errors.Is(err, ErrPDFTooLarge) ||
		errors.Is(err, ErrPDFCorrupt) ||
		errors.Is(err, ErrPDFScanned) ||
		errors.Is(err, ErrPageRangeOutOfDocument) ||
		errors.Is(err, ErrPageRangeWithoutText) {
		return flow.CauseData
	}
	return flow.CauseUnknown
}
