package pdf

import (
	"context"
	"errors"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

type translator struct{}

// NewTranslator construye un flow.Translator para errores de extracción de PDF.
func NewTranslator() flow.Translator {
	return translator{}
}

// Cause clasifica los centinelas de PDF inválido como CauseData, cancelación como "" y el resto como CauseUnknown.
func (translator) Cause(_ context.Context, err error) flow.Cause {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	if errors.Is(err, ErrPDFEmpty) ||
		errors.Is(err, ErrPDFTooLarge) ||
		errors.Is(err, ErrPDFCorrupt) ||
		errors.Is(err, ErrPDFScanned) {
		return flow.CauseData
	}
	return flow.CauseUnknown
}
