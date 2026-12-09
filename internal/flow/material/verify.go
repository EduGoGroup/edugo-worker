package material

import (
	"context"

	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// runVerify ejecutará la verificación por candidata consolidada.
func (f *Flow) runVerify(ctx context.Context, jobID string, chunk *m2m.NextChunk, artifacts materialpipeline.ChunkArtifactsV1, cands []materialpipeline.ConsolidatedCandidate) ([]m2m.CandidatePayload, error) {
	return nil, nil
}
