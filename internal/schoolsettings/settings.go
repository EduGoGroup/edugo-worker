package schoolsettings

import (
	"context"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
)

// Constantes compartidas de política de pipeline por escuela (design 039/043).
const (
	KeyPipelineMode = "llm.pipeline.mode"
	PipelineModeOff = "off"
	PipelineModeOn  = "on"
)

// Reader es la porción del SettingsClient M2M que consumen los processors
// para leer la configuración resuelta de una escuela. *m2m.SettingsClient la
// satisface.
type Reader interface {
	GetSettings(ctx context.Context, schoolID string) (m2m.SchoolSettings, error)
}

// ValueOr devuelve el valor resuelto de una clave o el default de plataforma
// cuando la clave no está presente o su valor es vacío.
func ValueOr(s m2m.SchoolSettings, key, def string) string {
	if v, ok := s.Get(key); ok && v != "" {
		return v
	}
	return def
}
