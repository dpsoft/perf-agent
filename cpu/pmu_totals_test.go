package cpu

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dpsoft/perf-agent/metrics"
)

// fakeTotals is a pmuSource whose reads are logged on ring, so a test can
// see them in order with the reader's calls.
type fakeTotals struct {
	ring   *fakeRing
	totals map[uint32]cpuPmuAcc
	loss   metrics.PMULoss
	calls  int
}

func (f *fakeTotals) Totals() (map[uint32]cpuPmuAcc, metrics.PMULoss, error) {
	f.calls++
	f.ring.note("totals")
	return f.totals, f.loss, nil
}

func allAvail() [pmuNrEvents]metrics.EventAvail {
	var a [pmuNrEvents]metrics.EventAvail
	for i, ev := range hwEvents {
		a[i] = metrics.EventAvail{Name: ev.name, Present: true}
	}
	return a
}

// measuredAcc is a process's totals with every event fully measured.
func measuredAcc(cycles, instr, cache, branch uint64) cpuPmuAcc {
	var a cpuPmuAcc
	a.Raw = [4]uint64{cycles, instr, cache, branch}
	a.Estimate = a.Raw
	a.Enabled = [4]uint64{1000, 1000, 1000, 1000}
	a.Running = a.Enabled
	return a
}

func newTotalsCollector(src *fakeTotals) (*CPUUsageCollector, *fakeRing) {
	ring := newFakeRing()
	src.ring = ring
	c := newCollector(ring)
	c.useCounters(src, allAvail())
	return c, ring
}

// The totals are read once, after the producer is frozen and the reader
// has drained and closed, and later Stops and snapshots reuse them.
func TestStopReadsTotalsOnceAfterDrain(t *testing.T) {
	src := &fakeTotals{totals: map[uint32]cpuPmuAcc{7: measuredAcc(100, 250, 3, 1)}}
	c, ring := newTotalsCollector(src)
	c.Start()
	ring.push(PidStat{TGID: 7, DeltaNs: 1000})

	stop := onceStop(c, func() error { ring.note("freeze"); return nil })
	for range 2 {
		if err := stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	}
	snap := c.GetSnapshot(false)
	_ = c.GetSnapshot(false)

	want := []string{"freeze", "flush", "flushed returned", "close", "totals"}
	if !slices.Equal(ring.log, want) {
		t.Errorf("order = %q, want %q", ring.log, want)
	}
	if src.calls != 1 {
		t.Errorf("totals read %d times, want once", src.calls)
	}
	p := snap.Processes[7].PMU
	if p == nil || p.Status != metrics.PMUOK || p.Events["instructions"].Raw != 250 {
		t.Fatalf("process 7 PMU = %+v", p)
	}
	if got := p.Ratios["ipc"].Value; got != 2.5 {
		t.Errorf("ipc = %v, want 2.5", got)
	}
	hw := snap.Processes[7].HardwareCounters
	if !hw.Available || hw.Cycles != 100 || hw.Instructions != 250 || hw.IPC != 2.5 {
		t.Errorf("legacy hardware counters = %+v", hw)
	}
}

// A freeze that may have let the handler keep counting makes every
// figure incomplete.
func TestSnapshotMarksAFailedFreezeIncomplete(t *testing.T) {
	src := &fakeTotals{totals: map[uint32]cpuPmuAcc{7: measuredAcc(100, 250, 3, 1)}}
	c, ring := newTotalsCollector(src)
	c.Start()
	ring.push(PidStat{TGID: 7, DeltaNs: 1000})

	_ = c.Stop(func() error { return errors.New("membarrier refused") })
	p := c.GetSnapshot(false).Processes[7].PMU
	if p.Status != metrics.PMUIncomplete || !p.Loss.FreezeIncomplete {
		t.Errorf("PMU = %+v, want incomplete with the freeze marked", p)
	}
	if p.Ratios["ipc"].Status != metrics.PMUIncomplete {
		t.Errorf("ipc = %+v, want incomplete", p.Ratios["ipc"])
	}
}

// Before Stop the handler is still writing the totals while they are
// copied, so a snapshot then cannot claim they agree: it is incomplete,
// marked as read while counting. After Stop the same totals are ok.
func TestSnapshotBeforeStopIsALiveRead(t *testing.T) {
	src := &fakeTotals{totals: map[uint32]cpuPmuAcc{7: measuredAcc(100, 250, 3, 1)}}
	c, ring := newTotalsCollector(src)
	c.Start()
	ring.push(PidStat{TGID: 7, DeltaNs: 1000})

	var p *metrics.PMUCounters
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if pm := c.GetSnapshot(false).Processes[7]; pm != nil {
			p = pm.PMU
			break
		}
	}
	if p == nil || p.Status != metrics.PMUIncomplete || !p.Loss.LiveRead {
		t.Fatalf("live PMU = %+v, want incomplete and marked as a live read", p)
	}

	_ = c.Stop(func() error { return nil })
	p = c.GetSnapshot(false).Processes[7].PMU
	if p.Status != metrics.PMUOK || p.Loss.LiveRead {
		t.Errorf("final PMU = %+v, want ok", p)
	}
}

// The admitted-processes block sums every process's totals.
func TestAdmittedBlockSumsProcesses(t *testing.T) {
	src := &fakeTotals{totals: map[uint32]cpuPmuAcc{
		7: measuredAcc(100, 250, 3, 1),
		9: measuredAcc(300, 150, 5, 2),
	}}
	c, ring := newTotalsCollector(src)
	c.Start()
	ring.push(PidStat{TGID: 7, DeltaNs: 1000})
	ring.push(PidStat{TGID: 9, DeltaNs: 1000})
	_ = c.Stop(func() error { return nil })

	adm := c.GetSnapshot(true).Admitted
	if adm == nil {
		t.Fatal("no admitted block")
	}
	if got := adm.Events["cycles"].Raw; got != 400 {
		t.Errorf("admitted cycles = %d, want 400", got)
	}
	if got := adm.Ratios["ipc"].Value; got != 1 {
		t.Errorf("admitted ipc = %v, want 1", got)
	}
}

// A process seen switching out but never in a measured slice has no
// counter figures: unavailable, with that reason, not zeros.
func TestProcessWithNoMeasuredSliceIsUnavailable(t *testing.T) {
	src := &fakeTotals{totals: map[uint32]cpuPmuAcc{}}
	c, ring := newTotalsCollector(src)
	c.Start()
	ring.push(PidStat{TGID: 7, DeltaNs: 1000})
	_ = c.Stop(func() error { return nil })

	p := c.GetSnapshot(false).Processes[7].PMU
	if p == nil || p.Status != metrics.PMUUnavailable {
		t.Fatalf("PMU = %+v, want unavailable", p)
	}
	if e := p.Events["cycles"]; e.Reason != "no measured slice" {
		t.Errorf("cycles = %+v, want reason %q", e, "no measured slice")
	}
	if c.GetSnapshot(false).Processes[7].HardwareCounters.Available {
		t.Error("legacy hardware counters available with nothing measured")
	}
}

// captureStdout returns what f prints.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	f()
	os.Stdout = stdout
	_ = w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

// Without exporters the collector prints the same hardware counter section
// as the console exporter, for one process and for the admitted set.
func TestCollectorPrintsTheCounterFigures(t *testing.T) {
	src := &fakeTotals{totals: map[uint32]cpuPmuAcc{7: measuredAcc(100, 250, 3, 1)}}
	c, ring := newTotalsCollector(src)
	c.avail[3] = metrics.EventAvail{Name: "branch_misses", Reason: "operation not supported"}
	c.Start()
	ring.push(PidStat{TGID: 7, DeltaNs: 1000})
	_ = c.Stop(func() error { return nil })

	out := captureStdout(t, func() { c.PrintMetrics(false, false) })
	for _, line := range []string{
		"  Total Instructions: 250\n",
		"  IPC (Instr/Cycle):  2.500\n",
		"  Total Branch Misses: not available (operation not supported)\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("targeted output lacks %q:\n%s", line, out)
		}
	}
	out = captureStdout(t, func() { c.PrintMetrics(true, false) })
	if !strings.Contains(out, "  Scope: admitted processes\n") || !strings.Contains(out, "  Total Cycles:           100\n") {
		t.Errorf("system-wide output:\n%s", out)
	}
}

// With no counters at all the snapshot still says, per event, why.
func TestNoCountersStillSaysWhy(t *testing.T) {
	ring := newFakeRing()
	c := newCollector(ring)
	var avail [pmuNrEvents]metrics.EventAvail
	for i, ev := range hwEvents {
		avail[i] = metrics.EventAvail{Name: ev.name, Reason: "no such device"}
	}
	c.useCounters(nil, avail)
	c.Start()
	ring.push(PidStat{TGID: 7, DeltaNs: 1000})
	_ = c.Stop(func() error { return nil })

	p := c.GetSnapshot(false).Processes[7].PMU
	if p == nil || p.Status != metrics.PMUUnavailable || p.Events["cycles"].Reason != "no such device" {
		t.Fatalf("PMU = %+v, want unavailable with the open error", p)
	}
}
