package gpu

import (
	"strconv"
	"testing"
)

// A steady stream through a small cache keeps each process's window as wide
// as its live values, not as wide as everything it has seen, and never
// spills into the map.
func TestTheWindowFollowsTheOldestLiveValue(t *testing.T) {
	c := NewLaunchCache(LaunchCacheConfig{Capacity: 64})
	for i := range 1 << 20 {
		c.Put(GPUKernelLaunch{Correlation: CorrelationID{Backend: BackendCUPTI, PID: 7, Value: strconv.Itoa(3*i + 1)}})
	}
	w := c.index.window(CorrelationID{Backend: BackendCUPTI, PID: 7})
	if w == nil || w.count != 64 {
		t.Fatalf("window %+v, want 64 live values", w)
	}
	if len(w.slots) > 256 {
		t.Errorf("window grew to %d slots for 64 live values three apart", len(w.slots))
	}
	if n := len(c.index.fallback); n != 0 {
		t.Errorf("%d correlations spilled into the map", n)
	}
}

// A process whose last launch is evicted leaves nothing behind in the index.
func TestAnEmptiedWindowIsForgotten(t *testing.T) {
	c := NewLaunchCache(LaunchCacheConfig{Capacity: 1})
	for pid := range uint32(1000) {
		c.Put(GPUKernelLaunch{Correlation: CorrelationID{Backend: BackendCUPTI, PID: pid + 1, Value: "1"}})
	}
	if n := len(c.index.byPID); n != 1 {
		t.Errorf("%d processes indexed, want only the live one", n)
	}
}

func TestCanonicalValueAcceptsOnlyFormatUintSpellings(t *testing.T) {
	for _, v := range []uint64{0, 1, 9, 10, 4242, ^uint64(0) - 1, ^uint64(0)} {
		if got, ok := canonicalValue(strconv.FormatUint(v, 10)); !ok || got != v {
			t.Errorf("canonicalValue(%d) = %d, %v", v, got, ok)
		}
	}
	for _, s := range []string{"", "00", "01", "-1", "+1", " 1", "1 ", "1e3", "0x10", "abc", "18446744073709551616", "99999999999999999999", "123456789012345678901"} {
		if v, ok := canonicalValue(s); ok {
			t.Errorf("canonicalValue(%q) = %d, accepted", s, v)
		}
	}
}
