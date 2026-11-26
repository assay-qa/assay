package triage

import (
	"math"
	"testing"
)

func TestComputeFlakeScore(t *testing.T) {
	cases := []struct {
		name        string
		flips       int
		flakyPasses int
		window      int
		want        float64
	}{
		{
			name:        "healthy_zero_flips",
			flips:       0,
			flakyPasses: 0,
			window:      20,
			want:        0.0,
		},
		{
			name:        "single_run_window_returns_zero",
			flips:       1,
			flakyPasses: 1,
			window:      1,
			want:        0.0,
		},
		{
			name:        "quarantine_threshold_example",
			flips:       10,
			flakyPasses: 4,
			window:      20,
			want:        100.0 * (0.65*(10.0/19.0) + 0.35*(4.0/20.0)),
		},
		{
			name:        "maximum_saturated_flakiness",
			flips:       19,
			flakyPasses: 20,
			window:      20,
			want:        100.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeFlakeScore(tc.flips, tc.flakyPasses, tc.window)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("ComputeFlakeScore(%d, %d, %d) = %.12f, want %.12f",
					tc.flips, tc.flakyPasses, tc.window, got, tc.want)
			}
		})
	}
}
