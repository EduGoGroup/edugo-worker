package material

import (
	"context"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// runPropose ejecutará las cinco llamadas de «preguntar» por tipo y la consolidación.
func (f *Flow) runPropose(ctx context.Context, jobID string, chunk *m2m.NextChunk, artifacts materialpipeline.ChunkArtifactsV1) ([]materialpipeline.ConsolidatedCandidate, error) {
	return nil, nil
}
