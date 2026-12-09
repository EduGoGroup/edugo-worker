package main

// material_flow_metrics.go — métricas del motor de flujo para el modo material
// (AR-WORKER.3): estado/razón/aparcados/reanudaciones del job, razones por trozo,
// veredicto del verificador (incluyendo unverified_<causa>) y conteo de intentos del
// observer por causa y paso.

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"

	"github.com/EduGoGroup/edugo-shared/textmatch"
	"github.com/EduGoGroup/edugo-worker/internal/client/m2m"
	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// chunkFlowMetrics resume el estado y reason_code final de un trozo.
type chunkFlowMetrics struct {
	Seq        int    `json:"seq"`
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code,omitempty"`
}

// flowCaseMetrics reúne las métricas propias del motor de flujo para un caso material.
type flowCaseMetrics struct {
	Outcome              string             `json:"outcome,omitempty"`
	ReasonCode           string             `json:"reason_code,omitempty"`
	WaitingOn            string             `json:"waiting_on,omitempty"`
	Parks                int                `json:"parks"`
	Resumes              int                `json:"resumes"`
	ChunksDegraded       int                `json:"chunks_degraded"`
	ChunksFailed         int                `json:"chunks_failed"`
	Chunks               []chunkFlowMetrics `json:"chunks"`
	CandidatesVerified   int                `json:"candidates_verified"`
	CandidatesRejected   int                `json:"candidates_rejected"`
	CandidatesUnverified int                `json:"candidates_unverified"`
	UnverifiedByReason   map[string]int     `json:"unverified_by_reason,omitempty"`
	TriesByCause         map[string]int     `json:"tries_by_cause,omitempty"`
	TriesByStep          map[string]int     `json:"tries_by_step,omitempty"`
}

// computeFlowMetrics calcula las métricas del motor de flujo a partir del resultado del riel.
func computeFlowMetrics(res *railResult) *flowCaseMetrics {
	if res == nil || res.store == nil {
		return nil
	}
	store := res.store
	m := &flowCaseMetrics{
		Chunks:             make([]chunkFlowMetrics, 0, len(store.chunks)),
		UnverifiedByReason: map[string]int{},
		TriesByCause:       map[string]int{},
		TriesByStep:        map[string]int{},
	}

	store.mu.Lock()
	if store.job.Outcome != nil {
		m.Outcome = *store.job.Outcome
	}
	if store.job.ReasonCode != nil {
		m.ReasonCode = *store.job.ReasonCode
	}
	if store.job.WaitingOn != nil {
		m.WaitingOn = *store.job.WaitingOn
	}
	m.Parks = store.parks
	m.Resumes = store.job.ResumeCount

	for _, c := range store.chunks {
		rc := ""
		if c.reasonCode != nil {
			rc = *c.reasonCode
		}
		m.Chunks = append(m.Chunks, chunkFlowMetrics{
			Seq:        c.seq,
			Status:     c.status,
			ReasonCode: rc,
		})
		switch {
		case c.status == storeStatusFailed:
			m.ChunksFailed++
		case c.status == storeStatusDone && rc != "":
			m.ChunksDegraded++
		}
	}

	for _, rec := range store.candidates {
		rc := ""
		if p := store.candidateReasons[rec.ID]; p != nil {
			rc = *p
		}
		switch {
		case rc == string(material.ReasonVerifierUnsupported):
			m.CandidatesRejected++
		case strings.HasPrefix(rc, "unverified_"):
			m.CandidatesUnverified++
			m.UnverifiedByReason[rc]++
		default:
			m.CandidatesVerified++
		}
	}
	store.mu.Unlock()

	for _, ev := range res.tries {
		if ev.Step != "" {
			m.TriesByStep[string(ev.Step)]++
		}
		if ev.Cause != "" {
			m.TriesByCause[string(ev.Cause)]++
		}
	}

	if len(m.UnverifiedByReason) == 0 {
		m.UnverifiedByReason = nil
	}
	if len(m.TriesByCause) == 0 {
		m.TriesByCause = nil
	}
	if len(m.TriesByStep) == 0 {
		m.TriesByStep = nil
	}
	return m
}

// flowTryCollector captura los flow.TryEvent emitidos por el motor durante la corrida.
type flowTryCollector struct {
	mu     sync.Mutex
	events []flow.TryEvent
}

func (c *flowTryCollector) record(ev flow.TryEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *flowTryCollector) snapshot() []flow.TryEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]flow.TryEvent, len(c.events))
	copy(out, c.events)
	return out
}

// countDedupeTextEmbedPairs clasifica los pares de dedupe resueltos por letras o coseno
// a partir del estado de candidatas vivas al entrar y al salir de la pasada.
func countDedupeTextEmbedPairs(ctx context.Context, before, after []m2m.CandidateRecord, dupHigh, dupLow float64) (pairsText, pairsEmbed int) {
	if dupHigh == 0 {
		dupHigh = 0.93
	}
	if dupLow == 0 {
		dupLow = 0.50
	}
	embedByID := make(map[string][]float32, len(after))
	for _, r := range after {
		var vec []float32
		if len(r.Embedding) > 0 && json.Unmarshal(r.Embedding, &vec) == nil && len(vec) > 0 {
			embedByID[r.ID] = vec
		}
	}
	type liveItem struct {
		text  string
		embed []float32
	}
	var items []liveItem
	for _, r := range before {
		if r.Status != candStatusCandidate {
			continue
		}
		p, err := materialpipeline.ValidateCandidatePayload(r.Payload)
		if err != nil || p == nil {
			continue
		}
		items = append(items, liveItem{text: p.QuestionText, embed: embedByID[r.ID]})
	}
	cascade := textmatch.NewCascade(textmatch.Exact{}, textmatch.NewFuzzy(0.85))
	for i := 0; i < len(items); i++ {
		for j := i + 1; j < len(items); j++ {
			res, err := cascade.Compare(ctx, items[i].text, items[j].text)
			if err == nil && res.Outcome == textmatch.OutcomeMatch {
				pairsText++
				continue
			}
			if cos, ok := cosineSim(items[i].embed, items[j].embed); ok && (cos >= dupHigh || cos < dupLow) {
				pairsEmbed++
			}
		}
	}
	return pairsText, pairsEmbed
}

func cosineSim(a, b []float32) (float64, bool) {
	if len(a) == 0 || len(a) != len(b) {
		return 0, false
	}
	var dot, na, nb float64
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		dot += fa * fb
		na += fa * fa
		nb += fb * fb
	}
	if na == 0 || nb == 0 {
		return 0, false
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb)), true
}
