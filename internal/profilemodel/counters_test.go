package profilemodel

import (
	"math"
	"testing"
)

func canonical(t *testing.T, f Fact) string {
	t.Helper()
	s, ok := f.Canonical()
	if !ok {
		t.Fatalf("%+v has no canonical value", f)
	}
	return s
}

func TestCountFacts(t *testing.T) {
	f := CountFact(MetricCycles, 1000)
	if f.Status != StatusOK || f.Unit != UnitEvents || f.Rounding != "exact" || canonical(t, f) != "1000" {
		t.Errorf("cycles 1000 = %+v", f)
	}
	if f := CountFact(MetricBranchMisses, 0); f.Status != StatusZero || canonical(t, f) != "0" {
		t.Errorf("a measured 0 = %+v", f)
	}
	if f := CountFact(MetricInstructions, math.MaxUint64); f.Status != StatusUnavailable || f.Reason == "" {
		t.Errorf("a count past int64 = %+v", f)
	}
}

// Rates are exact quotients of the raw counts, at 3 decimal places, and
// may exceed 1.
func TestRateFacts(t *testing.T) {
	for _, c := range []struct {
		metric   string
		num, den uint64
		unit     string
		want     string
	}{
		{MetricIPC, 2500, 1000, UnitInstructionsPerCycle, "2.500"},
		{MetricIPC, 1, 3, UnitInstructionsPerCycle, "0.333"},
		{MetricIPC, 2, 3, UnitInstructionsPerCycle, "0.667"},
		{MetricCacheMissesPerKinstr, 30, 2500, UnitMissesPerKinstr, "12.000"},
		{MetricBranchMissesPerKinstr, 12, 2500, UnitMissesPerKinstr, "4.800"},
		{MetricIPC, math.MaxUint64, math.MaxUint64 / 2, UnitInstructionsPerCycle, "2.000"},
	} {
		f := RateFact(c.metric, c.num, c.den)
		if f.Status != StatusOK || f.Unit != c.unit || f.Rounding != "0.001 ratio" || canonical(t, f) != c.want {
			t.Errorf("%s %d/%d = %+v (%s), want %s", c.metric, c.num, c.den, f, canonical(t, f), c.want)
		}
	}
	if f := RateFact(MetricIPC, 5, 0); f.Status != StatusUnavailable {
		t.Errorf("a rate over 0 = %+v", f)
	}
}

func TestCounterMetricsAreKnown(t *testing.T) {
	for _, m := range CounterMetrics() {
		if !IsCounterMetric(m) {
			t.Errorf("%s is not a counter metric", m)
		}
		if _, ok := PolicyFor(m); !ok {
			t.Errorf("%s has no rounding", m)
		}
	}
	if IsCounterMetric(MetricSelf) {
		t.Error("self is a counter metric")
	}
}
