package pmfixture

import (
	"bytes"
	"testing"

	"github.com/dpsoft/perf-agent/metrics"
)

// PMUPID is the process the counters fixtures describe. It is above the
// kernel's PID limit, so no process has it and the comm the writer looks up
// is always empty: the fixtures are the same bytes on every host.
const PMUPID = 1<<22 + 1

var pmuEvents = [4]string{"cycles", "instructions", "cache_misses", "branch_misses"}

// pmuDoc writes the counters perf-agent --pmu-output x.json writes for one
// process with in's totals, through perf-agent's own writer.
func pmuDoc(tb testing.TB, in metrics.PMUInput) []byte {
	tb.Helper()
	pmu := metrics.BuildPMU(in)
	snap := metrics.NewMetricsSnapshot(false)
	snap.Processes[PMUPID] = &metrics.ProcessMetrics{PID: PMUPID, PMU: &pmu}
	var b bytes.Buffer
	if err := (&metrics.PMUJSONExporter{Writer: &b}).Export(tb.Context(), snap); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

// PMUBasic is one process with every event counted the whole time: cycles
// 1000, instructions 2500, cache misses 30, branch misses 12, so IPC 2.5.
func PMUBasic(tb testing.TB) []byte {
	in := metrics.PMUInput{
		Raw:      [4]uint64{1000, 2500, 30, 12},
		Enabled:  [4]uint64{1e9, 1e9, 1e9, 1e9},
		WindowNs: 1e9,
	}
	in.Estimate, in.Running = in.Raw, in.Enabled
	for i, n := range pmuEvents {
		in.Avail[i] = metrics.EventAvail{Name: n, Present: true}
	}
	return pmuDoc(tb, in)
}

// PMUUnavailable is the same process on a host with no PMU: every event
// unavailable, with the error perf_event_open gave.
func PMUUnavailable(tb testing.TB) []byte {
	in := metrics.PMUInput{WindowNs: 1e9}
	for i, n := range pmuEvents {
		in.Avail[i] = metrics.EventAvail{Name: n, Reason: "no such device"}
	}
	return pmuDoc(tb, in)
}
