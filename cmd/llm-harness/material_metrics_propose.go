package main

// material_metrics_propose.go — las cuentas de «preguntar» por tipo y del verificador
// (HU-WORKER.5): trozos sin preguntas, tipos agotados por trozo, y candidatas
// verificadas, rechazadas y sin verificar por tipo, con las rechazadas enteras para
// leerlas. Como el resto del modo material, cuenta sin juzgar (ADR 0048).

import (
	"context"
	"encoding/json"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// verification es una llamada al verificador y lo que devolvió.
type verification struct {
	ChunkText    string          `json:"-"`
	QuestionType string          `json:"question_type"`
	Payload      json.RawMessage `json:"payload"`
	Retry        bool            `json:"retry"`
	Verdict      string          `json:"verdict,omitempty"`
	ErrorKind    string          `json:"error_kind,omitempty"`
}

func (p *probeModel) VerifyCandidate(ctx context.Context, req llm.VerifyCandidateRequest) (llm.VerifyVerdict, error) {
	start := time.Now()
	verdict, err := p.inner.VerifyCandidate(ctx, req)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verify.add(time.Since(start), err, req.Temperature != nil)
	raw, _ := req.Candidate.Marshal()
	v := verification{
		ChunkText: p.lastChunk, QuestionType: req.Candidate.QuestionType, Payload: raw,
		Retry: req.Temperature != nil, Verdict: string(verdict), ErrorKind: classifyModelError(err),
	}
	p.verdicts = append(p.verdicts, v)
	return verdict, err
}

// verifyCounts son las cuentas del verificador para un tipo de pregunta.
type verifyCounts struct {
	Verified   int `json:"verified"`
	Rejected   int `json:"rejected"`
	Unverified int `json:"unverified"`
}

// rejectedRun es una candidata que el verificador rechazó, entera.
type rejectedRun struct {
	ChunkSeq int             `json:"chunk_seq"`
	Section  int             `json:"section"`
	Type     string          `json:"question_type"`
	Payload  json.RawMessage `json:"payload"`
	Verdict  string          `json:"verdict"`
}

// proposeMetrics son las cuentas nuevas de la HU-WORKER.5.
type proposeMetrics struct {
	// ChunksWithoutProposed: trozos en los que «preguntar» no dejó ninguna candidata.
	ChunksWithoutProposed int `json:"chunks_without_proposed"`
	// ChunksWithoutStored: trozos sin ninguna candidata guardada (tras contrato y verificador).
	ChunksWithoutStored int `json:"chunks_without_stored"`
	// ExhaustedByType: cuántos trozos agotaron los intentos de cada tipo.
	ExhaustedByType map[string]int `json:"exhausted_by_type"`
	// Verify: por tipo, lo que dijo el verificador (vacío si no corrió).
	Verify   map[string]*verifyCounts `json:"verify_by_type"`
	Rejected []rejectedRun            `json:"rejected_by_verifier"`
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

// applyVerdicts cuenta lo que dijo el verificador: de cada candidata, su última llamada
// (el reintento, si la primera salió inválida).
func applyVerdicts(m *caseMetrics, verdicts []verification, seqOfText map[string]int, sectionOfSeq map[int]int) {
	type key struct{ chunk, payload string }
	final := map[key]verification{}
	var order []key
	for _, v := range verdicts {
		k := key{v.ChunkText, string(v.Payload)}
		if _, seen := final[k]; !seen {
			order = append(order, k)
		}
		final[k] = v
	}
	for _, k := range order {
		v := final[k]
		counts := m.Propose.Verify[v.QuestionType]
		if counts == nil {
			counts = &verifyCounts{}
			m.Propose.Verify[v.QuestionType] = counts
		}
		switch {
		case v.ErrorKind != "":
			counts.Unverified++
		case v.Verdict == string(llm.VerifyUnsupported):
			counts.Rejected++
			seq := seqOfText[v.ChunkText]
			m.Propose.Rejected = append(m.Propose.Rejected, rejectedRun{
				ChunkSeq: seq, Section: sectionOfSeq[seq], Type: v.QuestionType, Payload: v.Payload, Verdict: v.Verdict,
			})
		default:
			counts.Verified++
		}
	}
}
