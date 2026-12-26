package cpu

import (
	"runtime"
	"testing"
	"time"
)

func sumPerCPU(t *testing.T, m *PMUMonitor) uint64 {
	t.Helper()
	var per []uint64
	if err := m.objs.RbSubmitted.Lookup(uint32(0), &per); err != nil {
		t.Fatalf("read rb_submitted: %v", err)
	}
	var n uint64
	for _, v := range per {
		n += v
	}
	return n
}

// After Stop the handler submits nothing more, and every record it did
// submit has been read: system-wide, so switches arrive from every CPU
// throughout.
func TestStopConsumesEverySubmittedRecord(t *testing.T) {
	requirePMUCaps(t)
	cpus := make([]uint, runtime.NumCPU())
	for i := range cpus {
		cpus[i] = uint(i)
	}
	m, err := NewPMUMonitor(0, true, cpus, nil)
	if err != nil {
		t.Fatalf("pmu: %v", err)
	}
	defer m.Close()

	time.Sleep(500 * time.Millisecond)
	if err := m.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	submitted := sumPerCPU(t, m)
	time.Sleep(100 * time.Millisecond)
	if later := sumPerCPU(t, m); later != submitted {
		t.Fatalf("handler still submitting after Stop: %d then %d", submitted, later)
	}
	m.collector.mu.Lock()
	consumed := m.collector.consumed
	m.collector.mu.Unlock()
	if submitted == 0 {
		t.Fatal("no records submitted")
	}
	if consumed != submitted {
		t.Errorf("consumed %d of %d submitted records", consumed, submitted)
	}
}
