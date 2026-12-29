package profilemodel

import (
	"math"
	"math/big"
	"slices"
)

// The hardware counter metrics: per process, the counts of perf-agent's
// counter group and the rates it derives from them.
const (
	MetricCycles                = "cycles"
	MetricInstructions          = "instructions"
	MetricCacheMisses           = "cache_misses"
	MetricBranchMisses          = "branch_misses"
	MetricIPC                   = "ipc"
	MetricCacheMissesPerKinstr  = "cache_misses_per_kinstr"
	MetricBranchMissesPerKinstr = "branch_misses_per_kinstr"
)

// The units of the counter metrics.
const (
	UnitEvents               = "events"
	UnitInstructionsPerCycle = "instructions/cycle"
	UnitMissesPerKinstr      = "misses/kinstr"
)

// counterUnits are the counter metrics and their units.
var counterUnits = map[string]string{
	MetricCycles:                UnitEvents,
	MetricInstructions:          UnitEvents,
	MetricCacheMisses:           UnitEvents,
	MetricBranchMisses:          UnitEvents,
	MetricIPC:                   UnitInstructionsPerCycle,
	MetricCacheMissesPerKinstr:  UnitMissesPerKinstr,
	MetricBranchMissesPerKinstr: UnitMissesPerKinstr,
}

// CounterMetrics are the counter metrics, sorted.
func CounterMetrics() []string {
	return slices.Sorted(func(yield func(string) bool) {
		for m := range counterUnits {
			if !yield(m) {
				return
			}
		}
	})
}

// IsCounterMetric reports whether metric is a hardware counter metric.
func IsCounterMetric(metric string) bool {
	_, ok := counterUnits[metric]
	return ok
}

// CounterUnit is metric's unit, "" for a metric that is not a counter.
func CounterUnit(metric string) string { return counterUnits[metric] }

// CountFact is an event count as measured: exact, zero status for 0, and
// unavailable for a count past what an exact fact holds.
func CountFact(metric string, v uint64) Fact {
	if v > math.MaxInt64 {
		return CounterUnavailable(metric, "the count is past 2^63-1, the largest exact fact")
	}
	return intFact(metric, int64(v), counterUnits[metric])
}

// RateFact is num/den, per thousand for the per-kinstr metrics, as an
// exact quotient rounded by the metric's policy. A rate over 0 is
// unavailable.
func RateFact(metric string, num, den uint64) Fact {
	if den == 0 {
		return CounterUnavailable(metric, "its denominator counted 0")
	}
	n := new(big.Int).SetUint64(num)
	if metric != MetricIPC {
		n.Mul(n, big.NewInt(1000))
	}
	exact := new(big.Rat).SetFrac(n, new(big.Int).SetUint64(den))
	v, _ := exact.Float64()
	f := Fact{Derived: new(v), Unit: counterUnits[metric], Status: StatusOK, Rounding: RoundingFor(metric), policy: policyOf(metric), exact: exact}
	if num == 0 {
		f.Status = StatusZero
	}
	return f
}

// CounterUnavailable is metric with no value, for reason.
func CounterUnavailable(metric, reason string) Fact {
	return unavailableFact(metric, counterUnits[metric], reason)
}
