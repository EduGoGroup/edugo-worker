package main

// material_metrics_propose.go — las cuentas de «preguntar» por tipo (HU-WORKER.5):
// trozos sin preguntas y tipos agotados por trozo. Como el resto del modo material,
// cuenta sin juzgar (ADR 0048).

// proposeMetrics son las cuentas nuevas de la HU-WORKER.5.
type proposeMetrics struct {
	// ChunksWithoutProposed: trozos en los que «preguntar» no dejó ninguna candidata.
	ChunksWithoutProposed int `json:"chunks_without_proposed"`
	// ChunksWithoutStored: trozos sin ninguna candidata guardada (tras el consolidador).
	ChunksWithoutStored int `json:"chunks_without_stored"`
	// ExhaustedByType: cuántos trozos agotaron los intentos de cada tipo.
	ExhaustedByType map[string]int `json:"exhausted_by_type"`
}

// applyProposals cuenta las llamadas finales de «preguntar» de un trozo, una por tipo.
func applyProposals(m *caseMetrics, cr *chunkRun, props []proposal) {
	for _, prop := range props {
		if prop.ErrorKind != "" {
			cr.ExhaustedTypes = append(cr.ExhaustedTypes, prop.QuestionType)
			m.Propose.ExhaustedByType[prop.QuestionType]++
			continue
		}
		cr.Proposed += len(prop.Candidates)
		for _, pc := range prop.Candidates {
			cr.ProposedTypes[pc.Type]++
			m.Generation.ProposedTypes[pc.Type]++
			if pc.Deictic != "" {
				m.Generation.DeicticStatements++
			}
			if !pc.Valid {
				m.Generation.DiscardedByContract = append(m.Generation.DiscardedByContract,
					discardedRun{ChunkSeq: cr.Seq, Type: pc.Type, Issues: pc.Issues})
			} else if pc.Type != prop.QuestionType {
				m.Generation.DiscardedByContract = append(m.Generation.DiscardedByContract,
					discardedRun{ChunkSeq: cr.Seq, Type: pc.Type, Issues: []string{"tipo distinto del pedido: " + prop.QuestionType}})
			}
		}
	}
	if cr.Proposed == 0 {
		m.Propose.ChunksWithoutProposed++
	}
}
