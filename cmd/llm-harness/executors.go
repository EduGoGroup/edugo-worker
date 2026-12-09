package main

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/llm"
	"github.com/EduGoGroup/edugo-worker/internal/llm/ollama"
	"github.com/EduGoGroup/edugo-worker/internal/policy"
)

const (
	retiredEnvLocalModel = "LLM_LOCAL_MODEL"
	retiredEnvEmbedModel = "LLM_EMBED_MODEL"
)

// checkRetiredEnv stops the harness if retired model environment variables are present.
func checkRetiredEnv() error {
	var present []string
	for _, name := range []string{retiredEnvLocalModel, retiredEnvEmbedModel} {
		if _, ok := os.LookupEnv(name); ok {
			present = append(present, name)
		}
	}
	if len(present) == 0 {
		return nil
	}
	return fmt.Errorf(
		"retired environment variable(s) %s set; pass -executor, -model, or -embed-model, or edit config/policy-<env>.json",
		strings.Join(present, ", "),
	)
}

// hostURLFlag parses repeatable -host name=URL flags.
type hostURLFlag map[string]string

func (h *hostURLFlag) String() string {
	if h == nil || len(*h) == 0 {
		return ""
	}
	names := make([]string, 0, len(*h))
	for name := range *h {
		names = append(names, name)
	}
	slices.Sort(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+(*h)[name])
	}
	return strings.Join(parts, ",")
}

func (h *hostURLFlag) Set(val string) error {
	name, rawURL, ok := strings.Cut(val, "=")
	name = strings.TrimSpace(name)
	rawURL = strings.TrimSpace(rawURL)
	if !ok || name == "" || rawURL == "" {
		return fmt.Errorf("invalid -host %q: expected name=URL", val)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("invalid -host URL %q", rawURL)
	}
	if *h == nil {
		*h = make(map[string]string)
	}
	if _, dup := (*h)[name]; dup {
		return fmt.Errorf("duplicate -host %q", name)
	}
	(*h)[name] = config.NormalizeHostURL(rawURL)
	return nil
}

type resolvedExecutors struct {
	Executor      string
	Host          string
	Model         string
	ModelOverride bool
	OutputCaps    map[llm.CallKind]int
	GenURL        string
	GenLoaded     *ollama.LoadedModel
	EmbedModel    string
	EmbedTimeout  time.Duration
	EmbedURL      string
	EmbedLoaded   *ollama.LoadedModel
}

func (r resolvedExecutors) psURLs() []string {
	var urls []string
	seen := make(map[string]struct{}, 2)
	for _, raw := range []string{r.GenURL, r.EmbedURL} {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		urls = append(urls, u)
	}
	return urls
}

func modeFlow(mode string) (string, error) {
	switch mode {
	case "bank", "review", "review-prep":
		return "review", nil
	case "prep":
		return "prep", nil
	case "generate", "material", "material-pairs", "relevance":
		return "material", nil
	default:
		return "", fmt.Errorf("unknown harness mode %q", mode)
	}
}

func resolveHarnessExecutor(pol policy.Policy, mode, executorFlag string) (policy.Executor, error) {
	if name := strings.TrimSpace(executorFlag); name != "" {
		ex, ok := pol.Executor(name)
		if !ok {
			return policy.Executor{}, fmt.Errorf("%w: unknown executor %q", policy.ErrInvalidPolicy, name)
		}
		if ex.Class != policy.ClassGenerate {
			return policy.Executor{}, fmt.Errorf("%w: executor %q has class %q, want %q", policy.ErrInvalidPolicy, ex.Name, ex.Class, policy.ClassGenerate)
		}
		return ex, nil
	}
	flow, err := modeFlow(mode)
	if err != nil {
		return policy.Executor{}, err
	}
	ex, ok := pol.Assigned(flow, policy.ClassGenerate)
	if !ok {
		return policy.Executor{}, fmt.Errorf("%w: flows.%s.executors.generate missing", policy.ErrInvalidPolicy, flow)
	}
	return ex, nil
}

func resolveHarnessExecutors(pol policy.Policy, mode, executorFlag, modelOverride, embedModelOverride, defaultOllamaURL string, hosts map[string]string) (resolvedExecutors, error) {
	genExec, err := resolveHarnessExecutor(pol, mode, executorFlag)
	if err != nil {
		return resolvedExecutors{}, err
	}

	genURL := config.NormalizeHostURL(defaultOllamaURL)
	if u, ok := hosts[genExec.Host]; ok && strings.TrimSpace(u) != "" {
		genURL = config.NormalizeHostURL(u)
	}
	if genURL == "" {
		return resolvedExecutors{}, fmt.Errorf("missing URL for host %q (pass -ollama-url or -host %s=URL)", genExec.Host, genExec.Host)
	}

	model := genExec.Model
	overridden := false
	if m := strings.TrimSpace(modelOverride); m != "" {
		model = m
		overridden = true
	}

	loadedByHost := make(map[string]*ollama.LoadedModel, 2)
	loadedFor := func(host string) *ollama.LoadedModel {
		if m, ok := loadedByHost[host]; ok {
			return m
		}
		m := ollama.NewLoadedModel()
		loadedByHost[host] = m
		return m
	}

	res := resolvedExecutors{
		Executor:      genExec.Name,
		Host:          genExec.Host,
		Model:         model,
		ModelOverride: overridden,
		OutputCaps:    genExec.OutputCaps,
		GenURL:        genURL,
		GenLoaded:     loadedFor(genExec.Host),
	}

	if mode == "material" || mode == "material-pairs" {
		embExec, ok := pol.Assigned("material", policy.ClassEmbed)
		if !ok {
			return resolvedExecutors{}, fmt.Errorf("%w: flows.material.executors.embed missing", policy.ErrInvalidPolicy)
		}
		embModel := strings.TrimSpace(embedModelOverride)
		if embModel == "" {
			embModel = embExec.Model
		}
		var embURL string
		if u, ok := hosts[embExec.Host]; ok && strings.TrimSpace(u) != "" {
			embURL = config.NormalizeHostURL(u)
		} else if embExec.Host == genExec.Host {
			embURL = genURL
		} else {
			return resolvedExecutors{}, fmt.Errorf("missing -host %s=URL for embed executor %q", embExec.Host, embExec.Name)
		}
		res.EmbedModel = embModel
		res.EmbedTimeout = config.DefaultHostEmbedTimeout
		res.EmbedURL = embURL
		res.EmbedLoaded = loadedFor(embExec.Host)
	}

	return res, nil
}
