package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// mergeMaps recursively merges overlay onto base without mutating either input map.
// Nested JSON objects are merged key-by-key; any other value (including explicit nil
// from JSON null) overwrites the base entry while keeping the key present.
func mergeMaps(base, overlay map[string]any) map[string]any {
	out := cloneMap(base)
	for k, ov := range overlay {
		bv, exists := out[k]
		bm, bIsMap := bv.(map[string]any)
		om, oIsMap := ov.(map[string]any)
		switch {
		case exists && bIsMap && oIsMap:
			out[k] = mergeMaps(bm, om)
		case oIsMap:
			out[k] = cloneMap(om)
		default:
			out[k] = ov
		}
	}
	return out
}

func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		if vm, ok := v.(map[string]any); ok {
			out[k] = cloneMap(vm)
		} else {
			out[k] = v
		}
	}
	return out
}

func parseMergedObject(obj map[string]any, file string) (Policy, Source, error) {
	canonical, err := json.Marshal(obj)
	if err != nil {
		return Policy{}, Source{}, fmt.Errorf("%w: canonicalize: %v", ErrInvalidPolicy, err)
	}
	sum := sha256.Sum256(canonical)
	digest := hex.EncodeToString(sum[:])

	p, err := decodeAndValidate(canonical)
	if err != nil {
		return Policy{}, Source{}, err
	}
	return p, Source{
		Version:     p.version,
		Environment: p.environment,
		File:        file,
		Digest:      digest,
	}, nil
}

func validateOverlayHeader(overlay map[string]any, wantEnv string) error {
	rawVer, ok := overlay["version"]
	numVer, isNum := rawVer.(json.Number)
	if !ok || !isNum {
		return invalidf("version", "must be integer 1")
	}
	if v, err := strconv.Atoi(string(numVer)); err != nil || v != 1 {
		return invalidf("version", "must be integer 1")
	}
	rawEnv, ok := overlay["environment"]
	envStr, isStr := rawEnv.(string)
	if !ok || !isStr || envStr != wantEnv {
		return invalidf("environment", "must equal %q", wantEnv)
	}
	return nil
}

func decodeObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing JSON data", ErrInvalidPolicy)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: root must be a JSON object", ErrInvalidPolicy)
	}
	return obj, nil
}

func invalidf(key, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalidPolicy, key, fmt.Sprintf(format, args...))
}

func isNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

func decodeStrict(key string, raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return invalidf(key, "must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return invalidf(key, "%v", err)
	}
	return nil
}

func decodeMap(key string, raw json.RawMessage) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, invalidf(key, "must be a JSON object")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return nil, invalidf(key, "%v", err)
	}
	return m, nil
}

func parseString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || isNull(raw) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func parseBool(raw json.RawMessage) (bool, bool) {
	if len(raw) == 0 || isNull(raw) {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, false
	}
	return b, true
}

func parseInt(raw json.RawMessage) (int, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s[0] == '"' {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	return v, err == nil
}

func parseFloat(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || isNull(raw) {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func parseDurationMin1s(key string, raw json.RawMessage) (time.Duration, error) {
	s, ok := parseString(raw)
	if !ok {
		return 0, invalidf(key, "must be a duration string")
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Second {
		return 0, invalidf(key, "must be a valid duration >= 1s")
	}
	return d, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
