package flow_test

import (
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/flow"
)

func TestClose_Table(t *testing.T) {
	cases := []struct {
		name        string
		tally       flow.Tally
		minimumMet  bool
		ownDegraded bool
		want        flow.FlowState
	}{
		{
			name:       "all_done_clean",
			tally:      flow.Tally{Done: 4},
			minimumMet: true,
			want:       flow.FlowDone,
		},
		{
			name:       "degraded_by_degraded_child",
			tally:      flow.Tally{Done: 3, Degraded: 1},
			minimumMet: true,
			want:       flow.FlowDoneDegraded,
		},
		{
			name:       "degraded_by_failed_child_with_minimum_met",
			tally:      flow.Tally{Done: 3, Failed: 1},
			minimumMet: true,
			want:       flow.FlowDoneDegraded,
		},
		{
			name:        "degraded_by_own_degraded_without_child_issues",
			tally:       flow.Tally{Done: 4},
			minimumMet:  true,
			ownDegraded: true,
			want:        flow.FlowDoneDegraded,
		},
		{
			name:       "failed_without_minimum",
			tally:      flow.Tally{Failed: 2, Degraded: 1},
			minimumMet: false,
			want:       flow.FlowFailed,
		},
		{
			name:        "failed_without_minimum_even_if_own_degraded",
			tally:       flow.Tally{Done: 0},
			minimumMet:  false,
			ownDegraded: true,
			want:        flow.FlowFailed,
		},
		{
			name:       "waiting_when_any_child_waiting",
			tally:      flow.Tally{Done: 2, Waiting: 1},
			minimumMet: true,
			want:       flow.FlowWaiting,
		},
		{
			name:       "waiting_takes_precedence_over_minimum_not_met",
			tally:      flow.Tally{Waiting: 1, Failed: 1},
			minimumMet: false,
			want:       flow.FlowWaiting,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := flow.Close(tc.tally, tc.minimumMet, tc.ownDegraded)
			if got != tc.want {
				t.Fatalf("Close(%+v, min=%v, own=%v) = %v, want %v",
					tc.tally, tc.minimumMet, tc.ownDegraded, got, tc.want)
			}
		})
	}
}
