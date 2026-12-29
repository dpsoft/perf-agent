package metrics

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

// A targeted snapshot with a root (follow mode) prints the root's block
// first and the other processes after it in PID order.
func TestConsoleTargetedPrintsRootFirstThenPIDOrder(t *testing.T) {
	snap := NewMetricsSnapshot(false)
	snap.Root = 30
	for _, pid := range []uint32{40, 30, 20, 50} {
		snap.Processes[pid] = &ProcessMetrics{PID: pid}
	}
	var out strings.Builder
	e := NewConsoleExporter(false)
	e.Writer = &out
	if err := e.Export(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, m := range regexp.MustCompile(`PID: (\d+)\)`).FindAllStringSubmatch(out.String(), -1) {
		order = append(order, m[1])
	}
	if got := strings.Join(order, ","); got != "30,20,40,50" {
		t.Fatalf("PID order %s, want 30,20,40,50", got)
	}
}

func pmuOf(in PMUInput) *PMUCounters { p := BuildPMU(in); return &p }

func fullInput() PMUInput {
	in := PMUInput{}
	for i, n := range eventNames {
		in.Avail[i] = EventAvail{Name: n, Present: true}
		in.Enabled[i], in.Running[i] = 1000, 1000
	}
	in.Raw = [4]uint64{1000, 2500, 30, 12}
	in.Estimate = in.Raw
	return in
}

func consoleOut(t *testing.T, snap *MetricsSnapshot, perPID bool) string {
	t.Helper()
	var out strings.Builder
	e := NewConsoleExporter(perPID)
	e.Writer = &out
	if err := e.Export(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func targeted(p *PMUCounters) *MetricsSnapshot {
	snap := NewMetricsSnapshot(false)
	snap.Processes[7] = &ProcessMetrics{PID: 7, PMU: p, HardwareCounters: legacyOf(p)}
	return snap
}

// legacyOf mirrors what the collector fills in HardwareCounterStats.
func legacyOf(p *PMUCounters) HardwareCounterStats {
	if p.Events["cycles"].Status == PMUUnavailable {
		return HardwareCounterStats{}
	}
	return HardwareCounterStats{Available: true, Cycles: p.Events["cycles"].Raw,
		Instructions: p.Events["instructions"].Raw, CacheMisses: p.Events["cache_misses"].Raw,
		IPC: p.Ratios["ipc"].Value, MissRate: p.Ratios["cache_misses_per_kinstr"].Value}
}

// With every event measured the existing lines are printed as they always
// were, and branch misses follow them.
func TestConsoleMeasuredKeepsExistingLines(t *testing.T) {
	out := consoleOut(t, targeted(pmuOf(fullInput())), false)
	want := "\nHardware Counters:\n" +
		"  Total Cycles:       1000\n" +
		"  Total Instructions: 2500\n" +
		"  Total Cache Misses: 30\n" +
		"  IPC (Instr/Cycle):  2.500\n" +
		"  Cache Misses/1K Instr: 12.000\n" +
		"  Total Branch Misses: 12\n" +
		"  Branch Misses/1K Instr: 4.800\n"
	if !strings.HasSuffix(out, want) {
		t.Errorf("output ends\n%q\nwant\n%q", out[max(0, len(out)-len(want)-40):], want)
	}
}

func TestConsoleUnavailableEventSaysWhy(t *testing.T) {
	in := fullInput()
	in.Avail[3] = EventAvail{Name: "branch_misses", Reason: "operation not supported"}
	out := consoleOut(t, targeted(pmuOf(in)), false)
	if !strings.Contains(out, "  Total Branch Misses: not available (operation not supported)\n") {
		t.Errorf("no reason for branch misses:\n%s", out)
	}
	if strings.Contains(out, "Branch Misses/1K Instr") {
		t.Errorf("a ratio of an unavailable event was printed:\n%s", out)
	}
}

func TestConsoleNothingCountedSaysWhy(t *testing.T) {
	var in PMUInput
	for i, n := range eventNames {
		in.Avail[i] = EventAvail{Name: n, Reason: "no such device"}
	}
	out := consoleOut(t, targeted(pmuOf(in)), false)
	if !strings.Contains(out, "\nHardware Counters: not available (no such device)\n") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out, "Total Cycles") {
		t.Errorf("printed a count with nothing counted:\n%s", out)
	}
}

func TestConsoleMultiplexedShowsEstimateAndCoverage(t *testing.T) {
	in := fullInput()
	in.Running[2] = 250 // cache misses counted a quarter of the time
	in.Estimate[2] = 120
	out := consoleOut(t, targeted(pmuOf(in)), false)
	if !strings.Contains(out, "  Total Cache Misses: 30 (estimate 120, counted 25.0% of the time)\n") {
		t.Errorf("output:\n%s", out)
	}
}

func TestConsoleIncompleteSaysWhatWasLost(t *testing.T) {
	in := fullInput()
	in.Loss = PMULoss{ReadErrors: 1, Gaps: 2, InsertFailures: 3}
	out := consoleOut(t, targeted(pmuOf(in)), false)
	if !strings.Contains(out, "  Incomplete: 1 read errors, 2 gaps, 3 map insert failures\n") {
		t.Errorf("output:\n%s", out)
	}
}

func TestConsoleLiveReadSaysSo(t *testing.T) {
	in := fullInput()
	in.Loss = PMULoss{LiveRead: true}
	out := consoleOut(t, targeted(pmuOf(in)), false)
	if !strings.Contains(out, "  Incomplete: 0 read errors, 0 gaps, 0 map insert failures, read while still counting\n") {
		t.Errorf("output:\n%s", out)
	}
}

func TestConsolePartlyUnmeasuredSaysWhy(t *testing.T) {
	in := fullInput()
	in.Running[2] = 500
	in.Unmeasured[2] = 500
	in.Estimate[2] = 60
	out := consoleOut(t, targeted(pmuOf(in)), false)
	want := "  Total Cache Misses: 30 (estimate 60, counted 50.0% of the time; incomplete: estimate leaves out slices where it never ran)\n"
	if !strings.Contains(out, want) {
		t.Errorf("output:\n%s", out)
	}
}

// The system-wide block sums the admitted processes and says so; with no
// counters it says why instead of printing zeros.
func TestConsoleSystemWideUsesTheAdmittedBlock(t *testing.T) {
	snap := NewMetricsSnapshot(true)
	snap.Processes[7] = &ProcessMetrics{PID: 7}
	snap.Admitted = pmuOf(fullInput())
	out := consoleOut(t, snap, false)
	for _, line := range []string{
		"\nHardware Counters:\n  Scope: admitted processes\n",
		"  Total Cycles:           1000\n",
		"  IPC (Instr/Cycle):      2.50\n",
		"  Cache Misses/1K Instr:  12.00\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("missing %q in:\n%s", line, out)
		}
	}

	var none PMUInput
	for i, n := range eventNames {
		none.Avail[i] = EventAvail{Name: n, Reason: "no such device"}
	}
	snap.Admitted = pmuOf(none)
	out = consoleOut(t, snap, false)
	if strings.Contains(out, "Total Cycles:           0") || !strings.Contains(out, "Hardware Counters: not available (no such device)") {
		t.Errorf("unavailable system-wide counters:\n%s", out)
	}
}
