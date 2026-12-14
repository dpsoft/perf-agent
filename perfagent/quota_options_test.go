package perfagent

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dpsoft/perf-agent/internal/gpuquota"
)

func TestGPUMaxWorkersValidation(t *testing.T) {
	base := []Option{WithPID(1), WithFollowChildren(), WithGPU("/shim.so")}
	with := func(extra ...Option) []Option { return append(append([]Option{}, base...), extra...) }
	for _, tc := range []struct {
		name string
		opts []Option
		want string
	}{
		{"count", with(WithGPUMaxWorkers(4)), ""},
		{"percent", with(WithGPUMaxWorkersPercent(10, 1, 8)), ""},
		{"percent unbounded", with(WithGPUMaxWorkersPercent(10, 0, 0)), ""},
		{"ledger", with(WithGPUMaxWorkers(4), WithGPUMaxWorkersLedger(65536)), ""},
		{"no follow", []Option{WithPID(1), WithGPU("/shim.so"), WithGPUMaxWorkers(4)}, "--gpu-max-workers needs --follow-children and --gpu"},
		{"no gpu", []Option{WithPID(1), WithFollowChildren(), WithPMU(), WithGPUMaxWorkers(4)}, "--gpu-max-workers needs --follow-children and --gpu"},
		{"zero", with(WithGPUMaxWorkers(0)), "--gpu-max-workers must be at least 1"},
		{"negative", with(WithGPUMaxWorkers(-2)), "--gpu-max-workers must be at least 1"},
		{"zero percent", with(WithGPUMaxWorkersPercent(0, 0, 0)), "--gpu-max-workers percentage must be between 1 and 100"},
		{"over 100", with(WithGPUMaxWorkersPercent(101, 0, 0)), "--gpu-max-workers percentage must be between 1 and 100"},
		{"min > max", with(WithGPUMaxWorkersPercent(10, 9, 2)), "--gpu-max-workers-min is greater than --gpu-max-workers-max"},
		{"ledger 0", with(WithGPUMaxWorkers(4), WithGPUMaxWorkersLedger(0)), "--gpu-max-workers-ledger must be between 1 and 65536"},
		{"ledger too big", with(WithGPUMaxWorkers(4), WithGPUMaxWorkersLedger(65537)), "--gpu-max-workers-ledger must be between 1 and 65536"},
		{"ledger without quota", with(WithGPUMaxWorkersLedger(10)), "--gpu-max-workers-ledger needs --gpu-max-workers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := cfgOf(tc.opts...).validate()
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.want)
		})
	}
}

func TestGPUWorkerHealthTimeoutReachesTheConfig(t *testing.T) {
	c := cfgOf(WithGPUWorkerHealthTimeout(3 * time.Second))
	require.Equal(t, 3*time.Second, c.GPUWorkerHealthTimeout)
}

func TestFollowReportCarriesGPUWorkersLines(t *testing.T) {
	ev := &events{}
	a := followAgent(t, &fakeControl{ev: ev}, ev)
	r := gpuquota.Report{Mode: "count 4", Target: 4, Charged: 4, LifetimesMore: 2}
	for i := range 64 {
		w := gpuquota.LifetimeHealth{TGID: uint32(100 + i), StartNS: 1, State: "granted", Health: "not_confirmed", LastValidAge: -1}
		if i == 7 {
			w.Health, w.EnableFailed = "unhealthy", 1
		}
		r.Lifetimes = append(r.Lifetimes, w)
	}
	buf := captureLog(t)
	a.logFollowReport(0, r.Lines(), nil)
	out := buf.String()
	require.Contains(t, out, "follow: gpu_workers: mode=count 4 target=4")
	require.Contains(t, out, "follow: gpu_worker: pid=107 start_ns=1 state=granted health=unhealthy enable_failed=1 ")
	require.Equal(t, 64, strings.Count(out, "follow: gpu_worker: pid="))
	require.Contains(t, out, "follow: gpu_worker: +2 more")
	// The quota lines come after every other follow line.
	require.Greater(t, strings.Index(out, "follow: gpu_workers:"), strings.Index(out, "follow: unwind tables:"))
}

func TestNoQuotaReportHasNoGPUWorkersLine(t *testing.T) {
	ev := &events{}
	a := followAgent(t, &fakeControl{ev: ev}, ev)
	buf := captureLog(t)
	a.logFollowReport(0, nil, nil)
	require.NotContains(t, buf.String(), "gpu_worker")
}

// mutatingProfiler stands for a profiler whose Close takes long enough for
// the quota to change meanwhile: a grant, or a death, lands while it joins.
type mutatingProfiler struct {
	slowProfiler
	granted *uint64
}

func (p *mutatingProfiler) Close() { *p.granted++; p.slowProfiler.Close() }

// The quota report is read after every profiler, the GPU one included, has
// closed: whatever changed while they shut down is in it.
func TestFollowReportQuotaIsReadAfterTheProfilersClose(t *testing.T) {
	ev := &events{}
	a := followAgent(t, &fakeControl{ev: ev}, ev)
	granted := uint64(1)
	a.cpuProfiler = &mutatingProfiler{slowProfiler{name: "cpu", ev: ev}, &granted}
	a.gpuQuotaReport = func() *gpuquota.Report {
		return &gpuquota.Report{Mode: "count 4", Target: 4, Granted: granted}
	}
	buf := captureLog(t)
	require.NoError(t, a.Close())
	require.Contains(t, buf.String(), "follow: gpu_workers: mode=count 4 target=4 live=0 charged=0 granted=2 ")
}
