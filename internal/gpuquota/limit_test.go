package gpuquota

import (
	"strings"
	"testing"
)

func TestLimitCountAndPercentTargets(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit Limit
		live  int
		want  int
	}{
		{"count ignores live", Limit{Count: 4}, 100, 4},
		{"count with no live", Limit{Count: 4}, 0, 4},
		{"10% of 64", Limit{Percent: 10}, 64, 7},
		{"10% of 60", Limit{Percent: 10}, 60, 6},
		{"10% of 1 rounds up", Limit{Percent: 10}, 1, 1},
		{"10% of 0", Limit{Percent: 10}, 0, 0},
		{"min clamps up", Limit{Percent: 10, Min: 2}, 1, 2},
		{"max clamps down", Limit{Percent: 50, Max: 8}, 64, 8},
		{"100%", Limit{Percent: 100}, 64, 64},
		{"huge live does not overflow", Limit{Percent: 100}, int(^uint(0) >> 1), int(^uint(0) >> 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.limit.Target(tc.live); got != tc.want {
				t.Fatalf("Target(%d) = %d, want %d", tc.live, got, tc.want)
			}
		})
	}
}

func TestLimitString(t *testing.T) {
	for _, tc := range []struct {
		limit Limit
		want  string
	}{
		{Limit{Count: 4}, "count 4"},
		{Limit{Percent: 10, Min: 1, Max: 8}, "percent 10 (1,8)"},
		{Limit{Percent: 10}, "percent 10 (0,none)"},
	} {
		if got := tc.limit.String(); got != tc.want {
			t.Errorf("%+v.String() = %q, want %q", tc.limit, got, tc.want)
		}
	}
}

func TestParseLimitAccepts(t *testing.T) {
	for _, tc := range []struct {
		spec     string
		min, max int
		want     Limit
	}{
		{"4", 0, 0, Limit{Count: 4}},
		{"10%", 0, 0, Limit{Percent: 10}},
		{"10%", 1, 8, Limit{Percent: 10, Min: 1, Max: 8}},
		{"100%", 0, 0, Limit{Percent: 100}},
		{" 3 ", 0, 0, Limit{Count: 3}},
	} {
		got, err := ParseLimit(tc.spec, tc.min, tc.max)
		if err != nil {
			t.Errorf("ParseLimit(%q, %d, %d): %v", tc.spec, tc.min, tc.max, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseLimit(%q, %d, %d) = %+v, want %+v", tc.spec, tc.min, tc.max, got, tc.want)
		}
	}
}

func TestParseLimitRejects(t *testing.T) {
	for _, tc := range []struct {
		spec     string
		min, max int
		want     string
	}{
		{"0", 0, 0, "--gpu-max-workers must be at least 1"},
		{"-1", 0, 0, "--gpu-max-workers must be at least 1"},
		{"0%", 0, 0, "--gpu-max-workers percentage must be between 1 and 100"},
		{"101%", 0, 0, "--gpu-max-workers percentage must be between 1 and 100"},
		{"x", 0, 0, "--gpu-max-workers"},
		{"", 0, 0, "--gpu-max-workers"},
		{"5%", 9, 2, "--gpu-max-workers-min is greater than --gpu-max-workers-max"},
		{"4", 1, 0, "--gpu-max-workers-min and --gpu-max-workers-max need a percentage"},
		{"4", 0, 8, "--gpu-max-workers-min and --gpu-max-workers-max need a percentage"},
		{"5%", -1, 0, "--gpu-max-workers-min"},
	} {
		_, err := ParseLimit(tc.spec, tc.min, tc.max)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ParseLimit(%q, %d, %d) err = %v, want it to contain %q", tc.spec, tc.min, tc.max, err, tc.want)
		}
	}
}
