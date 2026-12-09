package policy

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var hostNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,19}$`)

//go:embed default.json
var defaultJSON []byte

type rawPolicy struct {
	Version      json.RawMessage `json:"version"`
	Environment  json.RawMessage `json:"environment"`
	CalibratedBy json.RawMessage `json:"calibrated_by"`
	Hosts        json.RawMessage `json:"hosts"`
	Executors    json.RawMessage `json:"executors"`
	UnknownCause json.RawMessage `json:"unknown_cause"`
	Flows        json.RawMessage `json:"flows"`
}

type rawHost struct {
	TurnWaitMax       json.RawMessage `json:"turn_wait_max"`
	Warmup            json.RawMessage `json:"warmup"`
	TimeoutsToService json.RawMessage `json:"timeouts_to_service"`
	Probe             json.RawMessage `json:"probe"`
}

type rawProbe struct {
	Enabled         json.RawMessage `json:"enabled"`
	Interval        json.RawMessage `json:"interval"`
	Timeout         json.RawMessage `json:"timeout"`
	FailuresToPause json.RawMessage `json:"failures_to_pause"`
}

type rawExecutor struct {
	Host            json.RawMessage `json:"host"`
	Class           json.RawMessage `json:"class"`
	Model           json.RawMessage `json:"model"`
	OutputCapTokens json.RawMessage `json:"output_cap_tokens"`
}

type rawUnknownCause struct {
	Attempts json.RawMessage `json:"attempts"`
}

type rawFlow struct {
	Executors json.RawMessage `json:"executors"`
	Lock      json.RawMessage `json:"lock"`
	Steps     json.RawMessage `json:"steps"`
}

type rawFlowExecutors struct {
	Generate json.RawMessage `json:"generate"`
	Embed    json.RawMessage `json:"embed"`
}

type rawStep struct {
	Attempts    json.RawMessage `json:"attempts"`
	Timeout     json.RawMessage `json:"timeout"`
	Retry       json.RawMessage `json:"retry"`
	OnExhausted json.RawMessage `json:"on_exhausted"`
}

type rawRetry struct {
	Temperature json.RawMessage `json:"temperature"`
	Seed        json.RawMessage `json:"seed"`
}

type rawOnExhausted struct {
	Child  json.RawMessage `json:"child"`
	Item   json.RawMessage `json:"item"`
	Step   json.RawMessage `json:"step"`
	Flow   json.RawMessage `json:"flow"`
	Reason json.RawMessage `json:"reason"`
}

// Default returns the validated embedded default policy.
func Default() Policy {
	p, _, _ := Parse(defaultJSON)
	return p
}

// Parse parses and validates a standalone policy JSON document.
func Parse(raw []byte) (Policy, Source, error) {
	obj, err := decodeObject(raw)
	if err != nil {
		return Policy{}, Source{}, err
	}
	return parseMergedObject(obj, "")
}

// Load loads and validates the embedded default policy merged with an optional environment file.
func Load(r Request) (Policy, Source, error) {
	dirs := r.Dirs
	if len(dirs) == 0 {
		dirs = DefaultDirs
	}
	if r.Env != "" {
		for _, dir := range dirs {
			candidate := filepath.Join(dir, fmt.Sprintf("policy-%s.json", r.Env))
			overlayRaw, err := os.ReadFile(candidate)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return Policy{}, Source{}, fmt.Errorf("%w: read %s: %v", ErrInvalidPolicy, candidate, err)
			}
			overlayMap, err := decodeObject(overlayRaw)
			if err != nil {
				return Policy{}, Source{}, err
			}
			if err := validateOverlayHeader(overlayMap, r.Env); err != nil {
				return Policy{}, Source{}, err
			}
			baseMap, err := decodeObject(defaultJSON)
			if err != nil {
				return Policy{}, Source{}, err
			}
			return parseMergedObject(mergeMaps(baseMap, overlayMap), candidate)
		}
	}
	return Parse(defaultJSON)
}

func decodeAndValidate(canonical []byte) (Policy, error) {
	var rp rawPolicy
	if err := decodeStrict("policy", canonical, &rp); err != nil {
		return Policy{}, err
	}
	ver, ok := parseInt(rp.Version)
	if !ok || ver != 1 {
		return Policy{}, invalidf("version", "must be integer 1")
	}
	env, ok := parseString(rp.Environment)
	if !ok || strings.TrimSpace(env) == "" {
		return Policy{}, invalidf("environment", "must be a non-empty string")
	}

	calibratedBy := make(map[string]string)
	if len(rp.CalibratedBy) > 0 && !isNull(rp.CalibratedBy) {
		cbMap, err := decodeMap("calibrated_by", rp.CalibratedBy)
		if err != nil {
			return Policy{}, err
		}
		for _, k := range sortedKeys(cbMap) {
			val, ok := parseString(cbMap[k])
			if !ok {
				return Policy{}, invalidf("calibrated_by."+k, "must be a string")
			}
			calibratedBy[k] = val
		}
	}

	hosts, err := validateHosts(rp.Hosts)
	if err != nil {
		return Policy{}, err
	}
	executors, err := validateExecutors(rp.Executors, hosts, calibratedBy)
	if err != nil {
		return Policy{}, err
	}
	for _, hName := range sortedKeys(hosts) {
		if w := hosts[hName].Warmup; w != "" {
			ex, exists := executors[w]
			if !exists || ex.Class != ClassGenerate || ex.Host != hName {
				return Policy{}, invalidf("hosts."+hName+".warmup", "must name a generate executor on host %q", hName)
			}
		}
	}

	var ruc rawUnknownCause
	if err := decodeStrict("unknown_cause", rp.UnknownCause, &ruc); err != nil {
		return Policy{}, err
	}
	unkAttempts, ok := parseInt(ruc.Attempts)
	if !ok || unkAttempts < 1 {
		return Policy{}, invalidf("unknown_cause.attempts", "must be integer >= 1")
	}

	flows, err := validateFlows(rp.Flows, executors)
	if err != nil {
		return Policy{}, err
	}
	return Policy{
		version:         ver,
		environment:     env,
		calibratedBy:    calibratedBy,
		hosts:           hosts,
		executors:       executors,
		unknownAttempts: unkAttempts,
		flows:           flows,
	}, nil
}

func validateHosts(raw json.RawMessage) (map[string]Host, error) {
	hostMap, err := decodeMap("hosts", raw)
	if err != nil {
		return nil, err
	}
	if len(hostMap) == 0 {
		return nil, invalidf("hosts", "at least one host is required")
	}
	hosts := make(map[string]Host, len(hostMap))
	for _, hName := range sortedKeys(hostMap) {
		hKey := "hosts." + hName
		if hName == "api" || !hostNamePattern.MatchString(hName) {
			return nil, invalidf(hKey, "invalid or reserved host name")
		}
		var rh rawHost
		if err := decodeStrict(hKey, hostMap[hName], &rh); err != nil {
			return nil, err
		}
		if len(rh.TurnWaitMax) == 0 || !isNull(rh.TurnWaitMax) {
			return nil, invalidf(hKey+".turn_wait_max", "must be null")
		}
		var warmup string
		if len(rh.Warmup) == 0 {
			return nil, invalidf(hKey+".warmup", "must be null or executor name")
		} else if !isNull(rh.Warmup) {
			w, ok := parseString(rh.Warmup)
			if !ok || w == "" {
				return nil, invalidf(hKey+".warmup", "must be null or non-empty executor name")
			}
			warmup = w
		}
		var tts int
		if len(rh.TimeoutsToService) == 0 {
			return nil, invalidf(hKey+".timeouts_to_service", "must be null or integer >= 2")
		} else if !isNull(rh.TimeoutsToService) {
			n, ok := parseInt(rh.TimeoutsToService)
			if !ok || n < 2 {
				return nil, invalidf(hKey+".timeouts_to_service", "must be null or integer >= 2")
			}
			tts = n
		}
		probe, err := validateProbe(hKey+".probe", rh.Probe)
		if err != nil {
			return nil, err
		}
		hosts[hName] = Host{Name: hName, Probe: probe, Warmup: warmup, TimeoutsToService: tts}
	}
	return hosts, nil
}

func validateProbe(pKey string, raw json.RawMessage) (Probe, error) {
	var rp rawProbe
	if err := decodeStrict(pKey, raw, &rp); err != nil {
		return Probe{}, err
	}
	enabled, ok := parseBool(rp.Enabled)
	if !ok {
		return Probe{}, invalidf(pKey+".enabled", "must be a boolean")
	}
	interval, err := parseDurationMin1s(pKey+".interval", rp.Interval)
	if err != nil {
		return Probe{}, err
	}
	timeout, err := parseDurationMin1s(pKey+".timeout", rp.Timeout)
	if err != nil {
		return Probe{}, err
	}
	if timeout >= interval {
		return Probe{}, invalidf(pKey+".timeout", "must be less than interval")
	}
	failures, ok := parseInt(rp.FailuresToPause)
	if !ok || failures < 1 {
		return Probe{}, invalidf(pKey+".failures_to_pause", "must be integer >= 1")
	}
	return Probe{Enabled: enabled, Interval: interval, Timeout: timeout, FailuresToPause: failures}, nil
}
