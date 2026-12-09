package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

var hexDigestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func writeEnvFile(t *testing.T, dir, env, content string) string {
	t.Helper()
	p := filepath.Join(dir, "policy-"+env+".json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestLoad_Overlay(t *testing.T) {
	t.Run("merges_nested_keys_preserving_base", func(t *testing.T) {
		dir := t.TempDir()
		path := writeEnvFile(t, dir, "cloud", `{
			"version": 1,
			"environment": "cloud",
			"hosts": {
				"local": {
					"timeouts_to_service": 6,
					"probe": { "enabled": false }
				}
			}
		}`)

		p, src, err := Load(Request{Env: "cloud", Dirs: []string{dir}})
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if src.Version != 1 || src.Environment != "cloud" || src.File != path || !hexDigestRe.MatchString(src.Digest) {
			t.Fatalf("unexpected source: %+v", src)
		}
		hosts := p.Hosts()
		if len(hosts) != 1 || hosts[0].Probe.Enabled || hosts[0].Probe.Interval != 5*time.Second || hosts[0].TimeoutsToService != 6 {
			t.Fatalf("unexpected merged host: %+v", hosts)
		}
	})

	t.Run("rejects_misspelled_key_in_overlay", func(t *testing.T) {
		dir := t.TempDir()
		writeEnvFile(t, dir, "local", `{
			"version": 1,
			"environment": "local",
			"hosts": {
				"local": { "probe": { "enabeld": false } }
			}
		}`)
		_, _, err := Load(Request{Env: "local", Dirs: []string{dir}})
		assertInvalidPolicyKey(t, err, "enabeld")
	})
}

func TestLoad_NullIsExplicit(t *testing.T) {
	dir := t.TempDir()
	writeEnvFile(t, dir, "local", `{
		"version": 1,
		"environment": "local",
		"executors": {
			"gen_main": {
				"output_cap_tokens": { "review_answer": null }
			}
		}
	}`)

	p, _, err := Load(Request{Env: "local", Dirs: []string{dir}})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	ex, ok := p.Executor("gen_main")
	if !ok {
		t.Fatal("missing gen_main")
	}
	if _, exists := ex.OutputCaps[llm.CallReviewAnswer]; exists {
		t.Fatalf("expected review_answer cap removed by null, got %v", ex.OutputCaps[llm.CallReviewAnswer])
	}
	if len(ex.OutputCaps) != 12 {
		t.Fatalf("expected 12 remaining numeric caps, got %d", len(ex.OutputCaps))
	}
}

func TestLoad_NoEnvFile(t *testing.T) {
	dir := t.TempDir()
	p, src, err := Load(Request{Env: "development", Dirs: []string{dir}})
	if err != nil {
		t.Fatalf("Load without env file failed: %v", err)
	}
	if src.File != "" || src.Environment != "default" || src.Version != 1 || !hexDigestRe.MatchString(src.Digest) {
		t.Fatalf("unexpected source for embedded fallback: %+v", src)
	}
	gen, ok := p.Assigned("material", ClassGenerate)
	if !ok || gen.Name != "gen_main" {
		t.Fatalf("unexpected assigned executor: %+v (ok=%v)", gen, ok)
	}
}

func TestLoad_EnvMismatch(t *testing.T) {
	dir := t.TempDir()
	writeEnvFile(t, dir, "local", `{"version": 1, "environment": "cloud"}`)
	_, _, err := Load(Request{Env: "local", Dirs: []string{dir}})
	assertInvalidPolicyKey(t, err, "environment")

	writeEnvFile(t, dir, "local", `{"environment": "local"}`)
	_, _, err = Load(Request{Env: "local", Dirs: []string{dir}})
	assertInvalidPolicyKey(t, err, "version")
}

func TestLoad_DigestStable(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	writeEnvFile(t, dirA, "local", `{"version":1,"environment":"local","unknown_cause":{"attempts":3}}`)
	writeEnvFile(t, dirB, "local", "{\n  \"unknown_cause\": { \"attempts\": 3 },\n  \"environment\": \"local\",\n  \"version\": 1\n}\n")

	_, srcA, err := Load(Request{Env: "local", Dirs: []string{dirA}})
	if err != nil {
		t.Fatalf("Load A: %v", err)
	}
	_, srcB, err := Load(Request{Env: "local", Dirs: []string{dirB}})
	if err != nil {
		t.Fatalf("Load B: %v", err)
	}
	if !hexDigestRe.MatchString(srcA.Digest) || srcA.Digest != srcB.Digest {
		t.Fatalf("expected identical 64-hex digest, got %q vs %q", srcA.Digest, srcB.Digest)
	}
}

func TestLoad_ShippedEnvsValid(t *testing.T) {
	configDir := filepath.Join("..", "..", "config")
	for _, env := range []string{"local", "cloud"} {
		t.Run(env, func(t *testing.T) {
			p, src, err := Load(Request{Env: env, Dirs: []string{configDir}})
			if err != nil {
				t.Fatalf("Load(%s) failed: %v", env, err)
			}
			wantFile := filepath.Join(configDir, "policy-"+env+".json")
			if src.Version != 1 || src.Environment != env || src.File != wantFile || !hexDigestRe.MatchString(src.Digest) {
				t.Fatalf("unexpected source for %s: %+v", env, src)
			}
			if _, ok := p.Assigned("material", ClassGenerate); !ok {
				t.Fatalf("missing material generate assignment in %s", env)
			}
		})
	}
}

func TestLoad_EnvAddsExecutorAndReassigns(t *testing.T) {
	dir := t.TempDir()
	writeEnvFile(t, dir, "local", `{
		"version": 1, "environment": "local",
		"calibrated_by": { "executors.gen_pdf.output_cap_tokens": "sin corrida" },
		"executors": { "gen_pdf": { "host": "local", "class": "generate", "model": "gemma4:e2b",
			"output_cap_tokens": { "review_answer": null, "judge_pair": null, "check_criterion": null,
				"extract_ideas": null, "score_relevance": null, "digest_summary": null, "digest_ideas": null,
				"propose_multiple_choice": null, "propose_multiple_select": null, "propose_true_false": null,
				"propose_short_answer": null, "propose_open_ended": null, "verify_candidate": null,
				"prepare_question": null, "generate_assessment": null } } },
		"flows": { "material": { "executors": { "generate": "gen_pdf" } } }
	}`)

	p, _, err := Load(Request{Env: "local", Dirs: []string{dir}})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	matGen, ok := p.Assigned("material", ClassGenerate)
	if !ok || matGen.Name != "gen_pdf" || matGen.Model != "gemma4:e2b" || len(matGen.OutputCaps) != 0 {
		t.Fatalf("unexpected material generate executor: %+v (ok=%v)", matGen, ok)
	}
	matEmb, ok := p.Assigned("material", ClassEmbed)
	if !ok || matEmb.Name != "embed_main" || matEmb.Model != "embeddinggemma" {
		t.Fatalf("material embed should stay embed_main, got: %+v (ok=%v)", matEmb, ok)
	}
	for _, flow := range []string{"review", "prep"} {
		gen, ok := p.Assigned(flow, ClassGenerate)
		if !ok || gen.Name != "gen_main" || len(gen.OutputCaps) != 13 {
			t.Fatalf("%s generate should stay gen_main with 13 caps, got: %+v (ok=%v)", flow, gen, ok)
		}
	}
}

func TestDefault_ThreeFlowsOneExecutor(t *testing.T) {
	p := Default()
	for _, flow := range []string{"material", "review", "prep"} {
		gen, ok := p.Assigned(flow, ClassGenerate)
		if !ok || gen.Name != "gen_main" || gen.Host != "local" || gen.Model != "gemma4:e4b" {
			t.Fatalf("%s generate mismatch: %+v (ok=%v)", flow, gen, ok)
		}
	}
	emb, ok := p.Assigned("material", ClassEmbed)
	if !ok || emb.Name != "embed_main" || emb.Host != "local" || emb.Model != "embeddinggemma" {
		t.Fatalf("material embed mismatch: %+v (ok=%v)", emb, ok)
	}
	for _, flow := range []string{"review", "prep"} {
		if _, ok := p.Assigned(flow, ClassEmbed); ok {
			t.Fatalf("expected no embed executor for %s", flow)
		}
	}
	hosts := p.Hosts()
	if len(hosts) != 1 || hosts[0].Name != "local" || hosts[0].Warmup != "gen_main" || hosts[0].TimeoutsToService != 4 {
		t.Fatalf("unexpected default hosts: %+v", hosts)
	}
	if p.UnknownAttempts() != 2 {
		t.Fatalf("expected unknown_cause.attempts=2, got %d", p.UnknownAttempts())
	}
}

func TestDefault_CapsAreTheOnesInDev(t *testing.T) {
	wantCaps := map[llm.CallKind]int{
		llm.CallReviewAnswer:          256,
		llm.CallJudgePair:             256,
		llm.CallCheckCriterion:        256,
		llm.CallExtractIdeas:          256,
		llm.CallScoreRelevance:        256,
		llm.CallDigestSummary:         512,
		llm.CallDigestIdeas:           768,
		llm.CallProposeMultipleChoice: 1024,
		llm.CallProposeMultipleSelect: 1024,
		llm.CallProposeTrueFalse:      1024,
		llm.CallProposeShortAnswer:    896,
		llm.CallProposeOpenEnded:      896,
		llm.CallVerifyCandidate:       256,
	}
	wantNulls := map[llm.CallKind]bool{
		llm.CallPrepareQuestion:    true,
		llm.CallGenerateAssessment: true,
	}

	raw, err := os.ReadFile("default.json")
	if err != nil {
		t.Fatalf("read default.json: %v", err)
	}
	var doc struct {
		Executors map[string]struct {
			Caps map[llm.CallKind]*int `json:"output_cap_tokens"`
		} `json:"executors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal default.json: %v", err)
	}
	rawCaps := doc.Executors["gen_main"].Caps
	if len(rawCaps) != 15 {
		t.Fatalf("expected 15 generation kinds written in default.json, got %d", len(rawCaps))
	}
	for _, kind := range llm.CallKinds() {
		if kind == llm.CallEmbed {
			if _, exists := rawCaps[kind]; exists {
				t.Fatal("embed must not appear in output_cap_tokens")
			}
			continue
		}
		ptr, exists := rawCaps[kind]
		if !exists {
			t.Fatalf("missing generation kind %q in default.json", kind)
		}
		if wantNulls[kind] && ptr != nil {
			t.Fatalf("expected %q to be null in default.json, got %d", kind, *ptr)
		}
		if want, ok := wantCaps[kind]; ok && (ptr == nil || *ptr != want) {
			t.Fatalf("expected %q=%d in default.json, got %v", kind, want, ptr)
		}
	}

	gen, ok := Default().Executor("gen_main")
	if !ok || len(gen.OutputCaps) != 13 {
		t.Fatalf("expected Default() gen_main to expose 13 numeric caps, got %+v (ok=%v)", gen, ok)
	}
	for kind, want := range wantCaps {
		if got := gen.OutputCaps[kind]; got != want {
			t.Fatalf("Default() cap %q=%d, want %d", kind, got, want)
		}
	}
}
