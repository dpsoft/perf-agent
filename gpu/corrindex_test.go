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

// windowSlotsBound is the most slots a window may hold for count live
// values: what it may grow to, with the slack it keeps before shrinking so
// that evictions do not resize it back and forth.
func windowSlotsBound(count int) int {
	return 4 * windowLimit(count)
}

func checkWindowBounds(t interface {
	Helper()
	Errorf(string, ...any)
}, c *LaunchCache) {
	t.Helper()
	for pid, ws := range c.index.byPID {
		for _, w := range ws {
			if len(w.slots) > windowSlotsBound(w.count) {
				t.Errorf("pid %d %s: %d slots for %d live values", pid, w.backend, len(w.slots), w.count)
			}
		}
	}
}

// Values far apart do not make a process's window as wide as their span:
// the far one goes to the map, and both are still found.
func TestASparseWindowSpillsIntoTheMap(t *testing.T) {
	c := NewLaunchCache(LaunchCacheConfig{})
	for pid := range uint32(64) {
		for _, v := range []string{"1", "524289"} {
			c.Put(GPUKernelLaunch{Correlation: CorrelationID{Backend: BackendCUPTI, PID: pid + 1, Value: v}})
		}
	}
	checkWindowBounds(t, c)
	for pid := range uint32(64) {
		for _, v := range []string{"1", "524289"} {
			if _, ok := c.Get(CorrelationID{Backend: BackendCUPTI, PID: pid + 1, Value: v}); !ok {
				t.Fatalf("pid %d value %s not found", pid+1, v)
			}
		}
	}
}

// A window that held many values and now holds few gives its slots back.
func TestAWindowShrinksAsItsValuesAreEvicted(t *testing.T) {
	const n = 10_000
	c := NewLaunchCache(LaunchCacheConfig{Capacity: n})
	for i := range n {
		c.Put(GPUKernelLaunch{Correlation: CorrelationID{Backend: BackendCUPTI, PID: 1, Value: strconv.Itoa(i + 1)}})
	}
	for i := range n - 2 {
		c.Put(GPUKernelLaunch{Correlation: CorrelationID{Backend: BackendCUPTI, PID: 2, Value: strconv.Itoa(i + 1)}})
	}
	if w := c.index.window(CorrelationID{Backend: BackendCUPTI, PID: 1}); w == nil || w.count != 2 {
		t.Fatalf("pid 1 window %+v, want 2 live values", w)
	}
	checkWindowBounds(t, c)
}

// Removing one backend's window of a process leaves no reference to it
// behind, even in the spare capacity of the process's window list.
func TestAForgottenWindowIsNotRetained(t *testing.T) {
	x := newCorrIndex()
	a := CorrelationID{Backend: BackendCUPTI, PID: 1, Value: "1"}
	b := CorrelationID{Backend: BackendLinuxDRM, PID: 1, Value: "1"}
	x.set(a, 0)
	x.set(b, 1)
	x.del(b)
	ws := x.byPID[1]
	if len(ws) != 1 {
		t.Fatalf("%d windows for pid 1, want 1", len(ws))
	}
	for i, w := range ws[len(ws):cap(ws)] {
		if w != nil {
			t.Errorf("spare slot %d still references the %s window", i, w.backend)
		}
	}
}

// A window whose live values end up far apart moves them into the map and
// goes away; every one is still found under its own correlation.
func TestAWindowWhoseValuesAreFarApartMovesThemToTheMap(t *testing.T) {
	const n = 1000
	c := NewLaunchCache(LaunchCacheConfig{Capacity: n})
	id := func(pid uint32, v int) CorrelationID {
		return CorrelationID{Backend: BackendCUPTI, PID: pid, Value: strconv.Itoa(v)}
	}
	for v := 1; v <= n; v++ {
		c.Put(GPUKernelLaunch{Correlation: id(1, v)})
	}
	// Replacing value 1 makes it the newest in the FIFO, so evictions now
	// leave 1 and n, the two ends of the window.
	c.Put(GPUKernelLaunch{Correlation: id(1, 1), KernelName: "again"})
	for v := 1; v <= n-2; v++ {
		c.Put(GPUKernelLaunch{Correlation: id(2, v)})
	}
	if w := c.index.window(id(1, 0)); w != nil {
		t.Errorf("pid 1 still has a window of %d slots for %d values", len(w.slots), w.count)
	}
	for _, v := range []int{1, n} {
		l, ok := c.Get(id(1, v))
		if !ok {
			t.Fatalf("pid 1 value %d not found after its window went", v)
		}
		if v == 1 && l.KernelName != "again" {
			t.Errorf("value 1 found as %q, want the replacement", l.KernelName)
		}
	}
	if _, ok := c.Get(id(1, 2)); ok {
		t.Error("an evicted value is found")
	}
	if c.Len() != n {
		t.Errorf("Len %d, want %d", c.Len(), n)
	}
	checkWindowBounds(t, c)
}
