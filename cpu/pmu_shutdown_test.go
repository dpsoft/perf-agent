package cpu

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/dpsoft/perf-agent/metrics"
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

// spin keeps this process on CPU for d, switching out often enough that
// sched_switch fires for it many times.
func spin(d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		for range 1 << 16 {
		}
		runtime.Gosched()
	}
}

// pmuAccFor sums one process's per-CPU totals in pmu_acc_map.
func pmuAccFor(t *testing.T, m *PMUMonitor, tgid uint32) pmuAcc {
	t.Helper()
	var per []pmuAcc
	if err := m.objs.PmuAccMap.Lookup(tgid, &per); err != nil {
		t.Fatalf("read pmu_acc_map[%d]: %v", tgid, err)
	}
	var sum pmuAcc
	for _, a := range per {
		for i := range 4 {
			sum.Raw[i] += a.Raw[i]
			sum.Estimate[i] += a.Estimate[i]
			sum.Enabled[i] += a.Enabled[i]
			sum.Running[i] += a.Running[i]
			sum.Unmeasured[i] += a.Unmeasured[i]
		}
	}
	return sum
}

// A targeted process's counts accumulate in pmu_acc_map, outside the ring
// buffer, with the time each counter was enabled and running.
func TestTrackedProcessAccumulatesCounts(t *testing.T) {
	requirePMUCaps(t)
	cpus := make([]uint, runtime.NumCPU())
	for i := range cpus {
		cpus[i] = uint(i)
	}
	pid := os.Getpid()
	m, err := NewPMUMonitor(pid, false, cpus, nil)
	if err != nil {
		t.Fatalf("pmu: %v", err)
	}
	defer m.Close()
	if m.hwPerf == nil {
		t.Skip("no hardware counters on this machine")
	}

	spin(300 * time.Millisecond)
	if err := m.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	acc := pmuAccFor(t, m, uint32(pid))
	if acc.Raw[0] == 0 || acc.Raw[1] == 0 {
		t.Errorf("no cycles or instructions counted: %+v", acc)
	}
	if acc.Running[0] == 0 || acc.Enabled[0] < acc.Running[0] {
		t.Errorf("cycles enabled %d, running %d", acc.Enabled[0], acc.Running[0])
	}
	if acc.Estimate[0] < acc.Raw[0] {
		t.Errorf("cycles estimate %d below raw %d", acc.Estimate[0], acc.Raw[0])
	}
	for e, a := range m.avail {
		if a.Present && acc.Enabled[e] == 0 {
			t.Errorf("%s is in the group but accrued no enabled time", a.Name)
		}
		if !a.Present && acc.Enabled[e] != 0 {
			t.Errorf("%s is not in the group (%s) but accrued %d ns", a.Name, a.Reason, acc.Enabled[e])
		}
	}
	t.Logf("avail %+v", m.avail)

	p := m.GetMetricsSnapshot(false).Processes[uint32(pid)].PMU
	if p == nil {
		t.Fatal("no PMU figures in the snapshot")
	}
	if p.Status == metrics.PMUUnavailable || p.Events["cycles"].Status == metrics.PMUUnavailable {
		t.Errorf("busy loop's counters unavailable: %+v", p)
	}
	if r, ok := p.Ratios["ipc"]; !ok || r.Value <= 0 {
		t.Errorf("ipc = %+v, %v; want a positive measurement", r, ok)
	}
	for name, e := range p.Events {
		if e.Status != metrics.PMUUnavailable && e.RunningNs == 0 {
			t.Errorf("%s reported as %s with no running time", name, e.Status)
		}
	}
	t.Logf("pmu %+v", *p)
}
