package policy

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

var (
	requiredFlows = []string{"material", "review", "prep"}
	targetStates  = map[Target][]string{
		TargetChild: {"degraded", "failed", "waiting_person"},
		TargetItem:  {"degraded"},
		TargetStep:  {"degraded"},
		TargetFlow:  {"failed"},
	}
)

func validateExecutors(raw json.RawMessage, hosts map[string]Host, calibratedBy map[string]string) (map[string]Executor, error) {
	execMap, err := decodeMap("executors", raw)
	if err != nil {
		return nil, err
	}
	executors := make(map[string]Executor, len(execMap))
	for _, eName := range sortedKeys(execMap) {
		if strings.TrimSpace(eName) == "" {
			return nil, invalidf("executors", "empty executor name")
		}
		eKey := "executors." + eName
		var re rawExecutor
		if err := decodeStrict(eKey, execMap[eName], &re); err != nil {
			return nil, err
		}
		hostName, ok := parseString(re.Host)
		if !ok || hostName == "" {
			return nil, invalidf(eKey+".host", "must name a declared host")
		}
		if _, exists := hosts[hostName]; !exists {
			return nil, invalidf(eKey+".host", "unknown host %q", hostName)
		}
		clsStr, ok := parseString(re.Class)
		cls := Class(clsStr)
		if !ok || (cls != ClassGenerate && cls != ClassEmbed) {
			return nil, invalidf(eKey+".class", "must be generate or embed")
		}
		model, ok := parseString(re.Model)
		if !ok || strings.TrimSpace(model) == "" {
			return nil, invalidf(eKey+".model", "must be a non-empty string")
		}
		caps, err := validateOutputCaps(eName, eKey+".output_cap_tokens", cls, re.OutputCapTokens, calibratedBy)
		if err != nil {
			return nil, err
		}
		executors[eName] = Executor{Name: eName, Host: hostName, Model: model, Class: cls, OutputCaps: caps}
	}
	return executors, nil
}

func validateOutputCaps(execName, capsKey string, cls Class, raw json.RawMessage, calibratedBy map[string]string) (map[llm.CallKind]int, error) {
	if cls == ClassEmbed {
		if len(raw) > 0 {
			return nil, invalidf(capsKey, "embed executor must not declare output_cap_tokens")
		}
		return nil, nil
	}
	capMap, err := decodeMap(capsKey, raw)
	if err != nil {
		return nil, err
	}
	allowedGen := make(map[llm.CallKind]bool, len(llm.CallKinds()))
	for _, k := range llm.CallKinds() {
		if k != llm.CallEmbed {
			allowedGen[k] = true
		}
	}
	for _, k := range sortedKeys(capMap) {
		if !allowedGen[llm.CallKind(k)] {
			return nil, invalidf(capsKey+"."+k, "invalid generation call kind")
		}
	}
	caps := make(map[llm.CallKind]int)
	for _, kind := range llm.CallKinds() {
		if kind == llm.CallEmbed {
			continue
		}
		rawVal, exists := capMap[string(kind)]
		if !exists {
			return nil, invalidf(capsKey+"."+string(kind), "missing generation call kind")
		}
		if isNull(rawVal) {
			continue
		}
		n, ok := parseInt(rawVal)
		if !ok || n < 1 {
			return nil, invalidf(capsKey+"."+string(kind), "must be null or integer >= 1")
		}
		caps[kind] = n
	}
	if len(caps) > 0 {
		calKey := "executors." + execName + ".output_cap_tokens"
		cal := strings.TrimSpace(calibratedBy[calKey])
		if cal == "" || strings.EqualFold(cal, "sin corrida") {
			return nil, invalidf("calibrated_by."+calKey, "numeric caps require calibration record")
		}
	}
	return caps, nil
}

func validateFlows(raw json.RawMessage, executors map[string]Executor) (map[string]flowPolicy, error) {
	flowMap, err := decodeMap("flows", raw)
	if err != nil {
		return nil, err
	}
	for _, fName := range sortedKeys(flowMap) {
		if !slices.Contains(requiredFlows, fName) {
			return nil, invalidf("flows."+fName, "unknown flow")
		}
	}
	flows := make(map[string]flowPolicy, len(requiredFlows))
	for _, fName := range requiredFlows {
		rawF, exists := flowMap[fName]
		if !exists {
			return nil, invalidf("flows."+fName, "missing required flow")
		}
		fp, err := validateFlow(fName, rawF, executors)
		if err != nil {
			return nil, err
		}
		flows[fName] = fp
	}
	return flows, nil
}

func validateFlow(fName string, rawF json.RawMessage, executors map[string]Executor) (flowPolicy, error) {
	fKey := "flows." + fName
	var rf rawFlow
	if err := decodeStrict(fKey, rawF, &rf); err != nil {
		return flowPolicy{}, err
	}
	var lock time.Duration
	if len(rf.Lock) > 0 {
		if fName != "review" {
			return flowPolicy{}, invalidf(fKey+".lock", "lock is only allowed on flows.review")
		}
		if !isNull(rf.Lock) {
			d, err := parseDurationMin1s(fKey+".lock", rf.Lock)
			if err != nil {
				return flowPolicy{}, err
			}
			lock = d
		}
	}
	exKey := fKey + ".executors"
	var rfe rawFlowExecutors
	if err := decodeStrict(exKey, rf.Executors, &rfe); err != nil {
		return flowPolicy{}, err
	}
	genName, ok := parseString(rfe.Generate)
	if genEx, exists := executors[genName]; !ok || !exists || genEx.Class != ClassGenerate {
		return flowPolicy{}, invalidf(exKey+".generate", "must name a generate executor")
	}
	assigned := map[Class]string{ClassGenerate: genName}
	if fName == "material" {
		embName, ok := parseString(rfe.Embed)
		if embEx, exists := executors[embName]; !ok || !exists || embEx.Class != ClassEmbed {
			return flowPolicy{}, invalidf(exKey+".embed", "must name an embed executor")
		}
		assigned[ClassEmbed] = embName
	} else if len(rfe.Embed) > 0 {
		return flowPolicy{}, invalidf(exKey+".embed", "embed executor is only allowed on flows.material")
	}

	steps := make(map[string]Step)
	if len(rf.Steps) > 0 && !isNull(rf.Steps) {
		stepMap, err := decodeMap(fKey+".steps", rf.Steps)
		if err != nil {
			return flowPolicy{}, err
		}
		for _, sName := range sortedKeys(stepMap) {
			sKey := fKey + ".steps." + sName
			svcReason := sName + "_service"
			if !ValidReason(svcReason) || IsReservedReason(svcReason) || IsReservedReason(sName) {
				return flowPolicy{}, invalidf(sKey, "invalid step service reason %q", svcReason)
			}
			st, err := validateStep(sKey, stepMap[sName])
			if err != nil {
				return flowPolicy{}, err
			}
			steps[sName] = st
		}
	}
	if fName == "review" && len(steps) > 0 {
		if lock < time.Second {
			return flowPolicy{}, invalidf("flows.review.lock", "required when flows.review has steps")
		}
		for _, sName := range sortedKeys(steps) {
			row := steps[sName]
			if row.Timeout < time.Second {
				return flowPolicy{}, invalidf("flows.review.steps."+sName+".timeout", "required when flows.review has steps")
			}
			if int64(row.Attempts) > int64((lock-1)/row.Timeout) {
				return flowPolicy{}, invalidf("flows.review.lock", "flows.review.steps.%s attempts*timeout must be < lock", sName)
			}
		}
	}
	return flowPolicy{executors: assigned, lock: lock, steps: steps}, nil
}

func validateStep(sKey string, rawS json.RawMessage) (Step, error) {
	var rs rawStep
	if err := decodeStrict(sKey, rawS, &rs); err != nil {
		return Step{}, err
	}
	attempts, ok := parseInt(rs.Attempts)
	if !ok || attempts < 1 {
		return Step{}, invalidf(sKey+".attempts", "must be integer >= 1")
	}
	var timeout time.Duration
	if len(rs.Timeout) > 0 && !isNull(rs.Timeout) {
		d, err := parseDurationMin1s(sKey+".timeout", rs.Timeout)
		if err != nil {
			return Step{}, err
		}
		timeout = d
	}
	var retry Retry
	if len(rs.Retry) > 0 && !isNull(rs.Retry) {
		rKey := sKey + ".retry"
		var rr rawRetry
		if err := decodeStrict(rKey, rs.Retry, &rr); err != nil {
			return Step{}, err
		}
		if len(rr.Temperature) > 0 && !isNull(rr.Temperature) {
			temp, ok := parseFloat(rr.Temperature)
			if !ok || temp < 0 || temp > 2 {
				return Step{}, invalidf(rKey+".temperature", "must be in [0, 2]")
			}
			retry.Temperature = &temp
		}
		if len(rr.Seed) > 0 && !isNull(rr.Seed) {
			seed, ok := parseInt(rr.Seed)
			if !ok || seed < 1 {
				return Step{}, invalidf(rKey+".seed", "must be integer >= 1")
			}
			retry.Seed = &seed
		}
	}
	oeKey := sKey + ".on_exhausted"
	var roe rawOnExhausted
	if err := decodeStrict(oeKey, rs.OnExhausted, &roe); err != nil {
		return Step{}, err
	}
	candidates := []struct {
		tgt Target
		raw json.RawMessage
	}{{TargetChild, roe.Child}, {TargetItem, roe.Item}, {TargetStep, roe.Step}, {TargetFlow, roe.Flow}}
	var target Target
	var state string
	count := 0
	for _, c := range candidates {
		if len(c.raw) == 0 {
			continue
		}
		count++
		stStr, ok := parseString(c.raw)
		if !ok || !slices.Contains(targetStates[c.tgt], stStr) {
			return Step{}, invalidf(oeKey+"."+string(c.tgt), "invalid target state")
		}
		target, state = c.tgt, stStr
	}
	if count != 1 {
		return Step{}, invalidf(oeKey, "must specify exactly one destination")
	}
	reason, ok := parseString(roe.Reason)
	if !ok || reason == "" || IsReservedReason(reason) {
		return Step{}, invalidf(oeKey+".reason", "invalid or reserved reason")
	}
	for _, cause := range exhaustedCauses {
		compound := reason + "_" + cause
		if !ValidReason(compound) || IsReservedReason(compound) {
			return Step{}, invalidf(oeKey+".reason", "invalid compound reason %q", compound)
		}
	}
	return Step{
		Attempts:    attempts,
		Timeout:     timeout,
		Retry:       retry,
		OnExhausted: OnExhausted{Target: target, State: state, Reason: reason},
	}, nil
}
