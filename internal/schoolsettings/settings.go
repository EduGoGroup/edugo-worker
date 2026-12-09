package schoolsettings

import (
	"context"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

// Shared per-school pipeline policy constants (design 039/043).
const (
	KeyPipelineMode = "llm.pipeline.mode"
	PipelineModeOff = "off"
	PipelineModeOn  = "on"
)

// Reader is the subset of the M2M SettingsClient consumed by processors to read
// a school's resolved configuration. *m2m.SettingsClient implements it.
type Reader interface {
	GetSettings(ctx context.Context, schoolID string) (m2m.SchoolSettings, error)
}

// ValueOr returns the resolved value for a key or the platform default when the
// key is absent or its value is empty.
func ValueOr(s m2m.SchoolSettings, key, def string) string {
	if v, ok := s.Get(key); ok && v != "" {
		return v
	}
	return def
}
