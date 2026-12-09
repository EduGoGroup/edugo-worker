package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

// timeoutCountingModel is a working fake provider that also reports consecutive timeouts
// like the production Ollama provider does: TimeoutsToService is 0, so the limit must
// come from the policy host.
type timeoutCountingModel struct {
	*fakeModel
	inARow atomic.Int64
}

func (m *timeoutCountingModel) TimedOutInARow() int    { return int(m.inARow.Load()) }
func (m *timeoutCountingModel) TimeoutsToService() int { return 0 }

// versionHost is a fake Ollama host answering /api/version; alive toggles 200/500.
type versionHost struct {
	srv   *httptest.Server
	alive atomic.Bool
	hits  atomic.Int64
}

func newVersionHost(t *testing.T) *versionHost {
	t.Helper()
	h := &versionHost{}
	h.alive.Store(true)
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/version" {
			http.NotFound(w, r)
			return
		}
		h.hits.Add(1)
		if !h.alive.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"version":"0.0.0"}`))
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// TestHarness_TimeoutsToServiceAndHostProbeWiring asserts the translators runRail really
// builds (buildRailCauses): the generation translator counts the model's consecutive
// timeouts against the policy host's timeouts_to_service, and asks the generation host's
// own /api/version probe below that limit.
func TestHarness_TimeoutsToServiceAndHostProbeWiring(t *testing.T) {
	pol, _, err := loadHarnessPolicy("local", 0, []string{"../../config"})
	if err != nil {
		t.Fatalf("loadHarnessPolicy: %v", err)
	}
	h, ok := policyHostByName(pol, "local")
	if !ok || h.TimeoutsToService < 2 {
		t.Fatalf("local host in policy = %+v (found=%v), want timeouts_to_service >= 2", h, ok)
	}
	limit := h.TimeoutsToService

	// Production provider from main.go has TimeoutsToService=0; railTimeoutCounter applies policy host's limit.
	p, err := buildProvider("local", providerFlags{
		ollamaURL:   "http://127.0.0.1:11434",
		ollamaModel: "gemma4:e4b",
	})
	if err != nil {
		t.Fatalf("buildProvider: %v", err)
	}
	if tc := railTimeoutCounter(newProbeModel(p.(railModel)), pol, "local"); tc == nil || tc.TimeoutsToService() != limit {
		t.Fatalf("railTimeoutCounter TimeoutsToService = %v, want %d", tc, limit)
	}

	host := newVersionHost(t)
	model := &timeoutCountingModel{fakeModel: workingModel()}
	deps := railDeps{calls: newCallRecorder(host.srv.URL)}
	causes, err := buildRailCauses(deps, pol, newProbeModel(model))
	if err != nil {
		t.Fatalf("buildRailCauses: %v", err)
	}
	ctx := context.Background()

	// Below the limit with the host alive: a timeout is the step's time, and the host was asked.
	model.inARow.Store(int64(limit - 1))
	before := host.hits.Load()
	if got := causes.gen.Cause(ctx, context.DeadlineExceeded); got != flow.CauseTime {
		t.Fatalf("gen cause at %d/%d timeouts, host alive = %q, want %q", limit-1, limit, got, flow.CauseTime)
	}
	if host.hits.Load() == before {
		t.Fatal("gen translator did not probe the generation host's /api/version")
	}

	// At the limit with the host still alive: escalates to service.
	model.inARow.Store(int64(limit))
	if got := causes.gen.Cause(ctx, context.DeadlineExceeded); got != flow.CauseService {
		t.Fatalf("gen cause at %d/%d timeouts, host alive = %q, want %q", limit, limit, got, flow.CauseService)
	}

	// Below the limit with the host down: the host probe decides service.
	model.inARow.Store(0)
	host.alive.Store(false)
	if got := causes.gen.Cause(ctx, context.DeadlineExceeded); got != flow.CauseService {
		t.Fatalf("gen cause with host down = %q, want %q", got, flow.CauseService)
	}
	if got := causes.embed.Cause(ctx, context.DeadlineExceeded); got != flow.CauseService {
		t.Fatalf("embed cause with host down = %q, want %q", got, flow.CauseService)
	}

	if hostVersionProbe(pol, "local", "") != nil {
		t.Fatal("expected nil hostVersionProbe for empty URL")
	}
}

// TestRunRail_PropagatesHostResolutionError: with a host URL known but the embed executor
// on a host without URL, runRail must stop with a permanent error instead of running the
// case with nil host probes.
func TestRunRail_PropagatesHostResolutionError(t *testing.T) {
	twoHostPol, _ := loadTestOverlayPolicy(t, `{
  "version": 1,
  "environment": "local",
  "hosts": {
    "gpu": {"turn_wait_max":null,"warmup":null,"timeouts_to_service":null,"probe":{"enabled":false,"interval":"5s","timeout":"1s","failures_to_pause":2}}
  },
  "executors": {
    "embed_alt": {"host": "gpu", "class": "embed", "model": "nomic-embed-text"}
  },
  "flows": {
    "material": {"executors": {"embed": "embed_alt"}}
  }
}`)
	deps := testDeps(workingModel())
	deps.policy = &twoHostPol
	deps.calls = newCallRecorder("http://127.0.0.1:11434")

	if _, err := resolveRailHosts(deps, twoHostPol, "material"); err == nil || !strings.Contains(err.Error(), "-host gpu=") {
		t.Fatalf("resolveRailHosts error = %v, want missing -host gpu=", err)
	}

	run := runMaterialCase(context.Background(), deps, prepareTestCase(t))
	if run.Outcome != outcomeNoDraft || len(run.Attempts) != 1 || !run.Attempts[0].Permanent ||
		!strings.Contains(run.Attempts[0].Error, "-host gpu=") {
		t.Fatalf("runMaterialCase with unresolvable hosts: outcome=%q attempts=%+v", run.Outcome, run.Attempts)
	}
}
