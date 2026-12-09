package policy

import (
	"regexp"
	"slices"
)

var reasonPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

var exhaustedCauses = []string{"quality", "time", "data", "unknown"}

var reservedReasonList = []string{
	"shutdown",
	"invalid_result",
	"no_time_left",
	"stale_no_heartbeat",
	"never_taken",
	"resume_exhausted",
}

var reservedReasonSet = map[string]bool{
	"shutdown":           true,
	"invalid_result":     true,
	"no_time_left":       true,
	"stale_no_heartbeat": true,
	"never_taken":        true,
	"resume_exhausted":   true,
}

// ValidReason reports whether s matches ^[a-z][a-z0-9_]{0,39}$.
func ValidReason(s string) bool {
	return reasonPattern.MatchString(s)
}

// IsReservedReason reports whether s is one of the 6 engine or learning reserved reasons.
func IsReservedReason(s string) bool {
	return reservedReasonSet[s]
}

// ReservedReasons returns a copy of the 6 reserved reason codes (engine + learning).
func ReservedReasons() []string {
	return slices.Clone(reservedReasonList)
}

// ExhaustedReasons returns the sorted, deduplicated <on_exhausted.reason>_<cause> list
// across all step rows configured in the policy.
func (p Policy) ExhaustedReasons() []string {
	seen := make(map[string]bool)
	var out []string
	for _, fp := range p.flows {
		for _, row := range fp.steps {
			if row.OnExhausted.Reason == "" {
				continue
			}
			for _, cause := range exhaustedCauses {
				compound := row.OnExhausted.Reason + "_" + cause
				if !seen[compound] {
					seen[compound] = true
					out = append(out, compound)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}
