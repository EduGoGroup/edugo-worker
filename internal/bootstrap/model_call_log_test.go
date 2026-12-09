package bootstrap

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// loggedLine is one line a fake logger received.
type loggedLine struct {
	level  string
	msg    string
	fields []any
}

// lineLogger is a logger.Logger that keeps every line.
type lineLogger struct {
	mu    sync.Mutex
	lines []loggedLine
}

func (l *lineLogger) add(level, msg string, fields []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, loggedLine{level: level, msg: msg, fields: fields})
}
func (l *lineLogger) Debug(msg string, f ...any)  { l.add("debug", msg, f) }
func (l *lineLogger) Info(msg string, f ...any)   { l.add("info", msg, f) }
func (l *lineLogger) Warn(msg string, f ...any)   { l.add("warn", msg, f) }
func (l *lineLogger) Error(msg string, f ...any)  { l.add("error", msg, f) }
func (l *lineLogger) Fatal(msg string, f ...any)  { l.add("fatal", msg, f) }
func (l *lineLogger) With(_ ...any) logger.Logger { return l }
func (l *lineLogger) Sync() error                 { return nil }

func fieldMap(t *testing.T, fields []any) map[string]any {
	t.Helper()
	if len(fields)%2 != 0 {
		t.Fatalf("odd number of fields: %v", fields)
	}
	m := map[string]any{}
	for i := 0; i < len(fields); i += 2 {
		m[fields[i].(string)] = fields[i+1]
	}
	return m
}

func TestObserveModelCall_LogsOneLine(t *testing.T) {
	cached := 640
	base := llm.ModelCall{
		Kind: llm.CallReviewAnswer, Model: "gemma4:e4b", Temperature: 0, Status: 200,
		PromptEvalCount: 812, PromptEvalCachedCount: &cached, EvalCount: 42,
		LoadDuration: 120 * time.Millisecond, PromptEvalDuration: 300 * time.Millisecond,
		EvalDuration: 900 * time.Millisecond, TotalDuration: 1400 * time.Millisecond,
		Wall: 1450 * time.Millisecond, DoneReason: "stop",
		Output: "TEXTO-DEL-ALUMNO-QUE-NO-SE-LOGUEA",
	}

	log := &lineLogger{}
	observeModelCall(log, "gen_main", "local")(base)
	if len(log.lines) != 1 {
		t.Fatalf("expected one line, got %d", len(log.lines))
	}
	line := log.lines[0]
	if line.level != "debug" || line.msg != "llamada a ollama" {
		t.Errorf("level=%s msg=%q", line.level, line.msg)
	}
	got := fieldMap(t, line.fields)
	want := map[string]any{
		"executor": "gen_main", "host": "local",
		"kind": "review_answer", "model": "gemma4:e4b", "status": 200,
		"prompt_eval_count": 812, "prompt_eval_cached_count": 640, "eval_count": 42,
		"load_duration_ms": int64(120), "prompt_eval_duration_ms": int64(300), "eval_duration_ms": int64(900),
		"total_duration_ms": int64(1400), "wall_ms": int64(1450), "done_reason": "stop",
	}
	if len(got) != len(want) {
		t.Errorf("fields: got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("field %s: got %v (%T), want %v (%T)", k, got[k], got[k], v, v)
		}
	}
	t.Logf("line: level=%s msg=%q %v", line.level, line.msg, line.fields)

	coldLoad := base
	coldLoad.LoadDuration = time.Second
	coldLoad.PromptEvalCachedCount = nil
	lengthCut := base
	lengthCut.DoneReason = "length"
	lengthCut.PromptEvalCachedCount = nil
	repeat := llm.ModelCall{Kind: llm.CallDigestSummary, Model: "m", Status: 500, ErrorKind: llm.CallErrorRepeatLimit}
	transport := llm.ModelCall{Kind: llm.CallEmbed, Model: "e", ErrorKind: llm.CallErrorTransport}
	embedOK := llm.ModelCall{Kind: llm.CallEmbed, Model: "e", Status: 200, PromptEvalCount: 9}
	unavailable := llm.ModelCall{Kind: llm.CallExtractIdeas, Model: "m", Status: 503}
	for _, tc := range []struct {
		name  string
		call  llm.ModelCall
		level string
	}{
		{"cold load", coldLoad, "info"},
		{"length", lengthCut, "info"},
		{"repeat limit 500", repeat, "info"},
		{"transport", transport, "info"},
		{"non-2xx status", unavailable, "info"},
		{"embed without done_reason", embedOK, "debug"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := &lineLogger{}
			observeModelCall(sub, "gen_main", "local")(tc.call)
			if len(sub.lines) != 1 || sub.lines[0].level != tc.level {
				t.Fatalf("expected one %s line, got %+v", tc.level, sub.lines)
			}
			if _, ok := fieldMap(t, sub.lines[0].fields)["prompt_eval_cached_count"]; ok {
				t.Errorf("an absent cached count must not be logged")
			}
			log.add(sub.lines[0].level, sub.lines[0].msg, sub.lines[0].fields)
		})
	}

	for _, l := range log.lines {
		if strings.Contains(fmt.Sprint(l.fields...), "TEXTO-DEL-ALUMNO") || strings.Contains(l.msg, "TEXTO-DEL-ALUMNO") {
			t.Fatal("the model output must never reach the log")
		}
	}
}
