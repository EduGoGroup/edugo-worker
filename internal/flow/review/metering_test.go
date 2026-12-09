package review

import "testing"

// The verdict line carries lane, calls, duration and provider; each call leaves its
// DEBUG line with its op, the engine's retries included.
func TestMetering_VerdictAndPerCallLines(t *testing.T) {
	model := newFakeModel(map[string][]scriptedReply{"review_answer": {invalidVerdict, validOpen}})
	r := newRig(t, newFakeLearning(openAnswer("a1")), model)
	process(t, r, reviewEvent(t, "attempt-1"))

	lines := r.log.byMsg("answer revisada por LLM")
	if len(lines) != 1 {
		t.Fatalf("%d líneas", len(lines))
	}
	f := lines[0].fields
	if f["lane"] != string(ReviewLaneGlobal) || f["llm_calls"] != 2 || f["provider"] != "fake" || f["duration_ms"] == nil ||
		f["verdict"] != "partial" || f["points_awarded"] != 5.0 {
		t.Fatalf("campos %+v", f)
	}
	calls := r.log.byMsg("llamada al modelo en revisión")
	if len(calls) != 2 || calls[0].fields["op"] != "review_answer" || calls[0].fields["answer_id"] != "a1" {
		t.Fatalf("líneas por llamada %+v", calls)
	}
}

// The line of an answer that goes to the teacher carries the lane and the calls too.
func TestMetering_StopLineCarriesLaneAndCalls(t *testing.T) {
	model := newFakeModel(map[string][]scriptedReply{"review_answer": {invalidVerdict}})
	r := newRig(t, newFakeLearning(openAnswer("a1")), model)
	process(t, r, reviewEvent(t, "attempt-1"))
	lines := r.log.byMsg("la IA no pudo corregir la respuesta")
	if len(lines) != 1 || lines[0].fields["lane"] != string(ReviewLaneGlobal) || lines[0].fields["llm_calls"] != 2 ||
		lines[0].fields["reason"] != "review_answer_quality" {
		t.Fatalf("línea %+v", lines)
	}
}

// Without calls, no provider is named.
func TestMetering_NoCallNoProvider(t *testing.T) {
	out := ReviewLaneResult{Lane: ReviewLaneBlankRule}
	for i, v := range reviewLogFields(out, "fake") {
		if v == "provider" {
			t.Fatalf("sin llamada no se nombra el proveedor (campo %d)", i)
		}
	}
}
