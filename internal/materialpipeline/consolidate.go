package materialpipeline

import (
	"encoding/json"
	"fmt"
)

// El consolidador de «preguntar» (HU-WORKER.5, D2 paso 1): junta las listas de las cinco
// llamadas de un trozo y descarta lo que no cumple el contrato o no es del tipo que se
// pidió. Es Go: el modelo no gasta una llamada en lo que ya se sabe roto.

// ProposedBatch es lo que devolvió UNA llamada de «preguntar»: el tipo pedido y sus
// candidatas, tal como las dio el modelo.
type ProposedBatch struct {
	RequestedType string
	Candidates    []CandidatePayloadV1
}

// ConsolidatedCandidate es una candidata que pasó el consolidador, con su JSON listo
// para persistir.
type ConsolidatedCandidate struct {
	Candidate CandidatePayloadV1
	Raw       json.RawMessage
}

// ConsolidateDiscard es una candidata descartada y por qué.
type ConsolidateDiscard struct {
	RequestedType string
	Index         int // su posición en la lista de su llamada
	QuestionType  string
	Reason        string
}

// Motivos de descarte que no salen del validador del contrato.
const (
	DiscardNotSerializable = "no serializable"
	DiscardWrongType       = "tipo distinto del pedido"
)

// Consolidate recorre las listas en su orden y, dentro de cada una, en el orden del
// modelo. Una candidata se queda si cumple CandidatePayloadV1 y es del tipo pedido.
// Listas vacías (o ninguna) dan una lista vacía, no un error.
func Consolidate(batches []ProposedBatch) ([]ConsolidatedCandidate, []ConsolidateDiscard) {
	kept := []ConsolidatedCandidate{}
	discarded := []ConsolidateDiscard{}
	for _, batch := range batches {
		for i, cand := range batch.Candidates {
			discard := ConsolidateDiscard{RequestedType: batch.RequestedType, Index: i, QuestionType: cand.QuestionType}
			raw, err := cand.Marshal()
			if err != nil {
				discard.Reason = DiscardNotSerializable + ": " + err.Error()
				discarded = append(discarded, discard)
				continue
			}
			if _, verr := ValidateCandidatePayload(raw); verr != nil {
				discard.Reason = verr.Error()
				discarded = append(discarded, discard)
				continue
			}
			if cand.QuestionType != batch.RequestedType {
				discard.Reason = fmt.Sprintf("%s: llegó %q, se pidió %q", DiscardWrongType, cand.QuestionType, batch.RequestedType)
				discarded = append(discarded, discard)
				continue
			}
			kept = append(kept, ConsolidatedCandidate{Candidate: cand, Raw: raw})
		}
	}
	return kept, discarded
}
