package main

// material_flow_metrics.go — flow-engine metrics for material mode (AR-WORKER.3):
// job outcome/reason/parks/resumes, per-chunk reasons, verifier verdicts (including
// unverified_<cause>), and observer attempt counts by cause and step.

import (
	"strings"
	"sync"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
	"github.com/EduGoGroup/edugo-worker/internal/flow/material"
)

// chunkFlowMetrics summarizes the final status and reason_code of a chunk.
type chunkFlowMetrics struct {
	Seq        int    `json:"seq"`
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code,omitempty"`
}

// flowCaseMetrics holds flow-engine-specific metrics for a material case.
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

// computeFlowMetrics computes flow-engine metrics from the rail execution result.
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

// flowTryCollector captures flow.TryEvent values emitted by the engine during the run.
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
