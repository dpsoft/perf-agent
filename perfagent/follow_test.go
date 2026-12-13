package perfagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"kernel.org/pub/linux/libs/security/libcap/cap"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/pprof"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
)

// events records the order of lifecycle calls across fakes.
type events struct {
	mu  sync.Mutex
	log []string
}

func (e *events) add(s string) { e.mu.Lock(); e.log = append(e.log, s); e.mu.Unlock() }
func (e *events) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.log)
}
func (e *events) index(s string) int { return slices.Index(e.list(), s) }

// fakeControl is a followControl that records its calls.
type fakeControl struct {
	ev        *events
	freezeErr error
	cfiFails  uint64
	runs      int
	closes    int
	mu        sync.Mutex
}

func (f *fakeControl) Run() {
	f.mu.Lock()
	f.runs++
	f.mu.Unlock()
	f.ev.add("follow.Run")
}
func (f *fakeControl) Freeze() error { f.ev.add("follow.Freeze"); return f.freezeErr }
func (f *fakeControl) Close() error {
	f.mu.Lock()
	f.closes++
	f.mu.Unlock()
	f.ev.add("follow.Close")
	return nil
}
func (f *fakeControl) Report() proctree.Report {
	f.mu.Lock()
	defer f.mu.Unlock()
	return proctree.Report{Failures: map[proctree.Signal]uint64{proctree.SignalCFI: f.cfiFails}}
}

// countFailure is what a profiler's late CFI build does through the tracker.
func (f *fakeControl) countFailure() { f.mu.Lock(); f.cfiFails++; f.mu.Unlock() }

// slowProfiler is a cpu/off-CPU profiler whose collection takes a while.
type slowProfiler struct {
	name string
	ev   *events
}

func (p *slowProfiler) SetCapture(pprof.CaptureWindow) {}
func (p *slowProfiler) Collect(io.Writer) error        { return nil }
func (p *slowProfiler) CollectAndWrite(string) error {
	p.ev.add(p.name + ".collect.start")
	time.Sleep(time.Second)
	p.ev.add(p.name + ".collect.end")
	return nil
}
func (p *slowProfiler) Close() { p.ev.add(p.name + ".Close") }

func followAgent(t *testing.T, ctl followControl, ev *events) *Agent {
	t.Helper()
	dir := t.TempDir()
	return &Agent{
		config: &Config{
			PID: 1, FollowChildren: true,
			EnableCPUProfile: true, CPUProfilePath: filepath.Join(dir, "cpu.pb.gz"),
			EnableOffCPUProfile: true, OffCPUProfilePath: filepath.Join(dir, "offcpu.pb.gz"),
		},
		cpuProfiler:    &slowProfiler{name: "cpu", ev: ev},
		offcpuProfiler: &slowProfiler{name: "offcpu", ev: ev},
		gpuStop:        func() { ev.add("gpuStop") },
		followCtl:      ctl,
		started:        true,
	}
}

func cfgOf(opts ...Option) *Config {
	c := DefaultConfig()
	for _, o := range opts {
		o(c)
	}
	return c
}

func TestConfigValidationFollowChildren(t *testing.T) {
	err := cfgOf(WithSystemWide(), WithFollowChildren(), WithPMU()).validate()
	require.EqualError(t, err, "--follow-children follows one process and its descendants; it cannot be combined with system-wide")
	require.NoError(t, cfgOf(WithPID(1), WithFollowChildren(), WithPMU()).validate())
}

func TestFollowChildrenRefusedOutsideHostPIDNamespace(t *testing.T) {
	defer func(f func() (bool, error)) { inInitPIDNamespace = f }(inInitPIDNamespace)
	inInitPIDNamespace = func() (bool, error) { return false, nil }
	started := false
	defer func(f func(proctree.Config) (followHandle, error)) { startFollow = f }(startFollow)
	startFollow = func(proctree.Config) (followHandle, error) { started = true; return followHandle{}, nil }

	a := &Agent{config: &Config{PID: 1, FollowChildren: true}}
	err := a.startFollowing(1)
	require.EqualError(t, err, "--follow-children needs the host PID namespace (hostPID)")
	require.False(t, started, "the tracker was started outside the host PID namespace")
}

func TestStopFreezesFollowBeforeGPUStopAndHoldsThroughCollects(t *testing.T) {
	ev := &events{}
	ctl := &fakeControl{ev: ev}
	a := followAgent(t, ctl, ev)
	require.NoError(t, a.Stop(context.Background()))
	require.NoError(t, a.Close())

	got := ev.list()
	require.Equal(t, "follow.Freeze", got[0], "Freeze must come first: %v", got)
	require.Equal(t, "gpuStop", got[1], "%v", got)
	for _, c := range []string{"cpu.collect.start", "offcpu.collect.start"} {
		require.Less(t, ev.index("follow.Freeze"), ev.index(c), "Freeze before %s", c)
	}
	closeAt := ev.index("follow.Close")
	require.Greater(t, closeAt, ev.index("cpu.collect.end"))
	require.Greater(t, closeAt, ev.index("offcpu.collect.end"))
	require.Greater(t, closeAt, ev.index("cpu.Close"), "the tracker closed before the profilers")
	require.Greater(t, closeAt, ev.index("offcpu.Close"))
	require.Equal(t, 1, ctl.closes)
}

func TestCloseWithoutStopFreezesBeforeDrainAndProfilerClose(t *testing.T) {
	for _, tc := range []struct {
		name      string
		freezeErr error
		noFlag    bool
	}{
		{name: "running"},
		{name: "freeze reports an error", freezeErr: errors.New("loop did not acknowledge")},
		{name: "no flag", noFlag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := &events{}
			ctl := &fakeControl{ev: ev, freezeErr: tc.freezeErr}
			a := followAgent(t, ctl, ev)
			slowDrain := func() { ev.add("gpuStop"); time.Sleep(time.Second); ev.add("gpuStop.end") }
			a.gpuStop = slowDrain
			if tc.noFlag {
				a.followCtl = nil
			}
			require.NoError(t, a.Close())

			got := ev.list()
			if tc.noFlag {
				require.NotContains(t, got, "follow.Freeze")
				return
			}
			require.Equal(t, "follow.Freeze", got[0], "%v", got)
			require.Less(t, ev.index("follow.Freeze"), ev.index("gpuStop"))
			require.Less(t, ev.index("gpuStop.end"), ev.index("cpu.Close"), "a profiler closed during the drain")
			require.Greater(t, ev.index("follow.Close"), ev.index("offcpu.Close"))
			if tc.freezeErr != nil {
				require.EqualValues(t, 1, a.followFreezeErrors)
			}
		})
	}
}

func TestCleanupBeforeRunClosesTheTracker(t *testing.T) {
	ev := &events{}
	ctl := &fakeControl{ev: ev}
	a := &Agent{config: &Config{PID: 1, FollowChildren: true}, followCtl: ctl}
	done := make(chan struct{})
	go func() { a.cleanup(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not return")
	}
	require.Equal(t, 1, ctl.closes)
	require.Zero(t, ctl.runs)
	require.Nil(t, a.followCtl)
	require.False(t, strings.Contains(strings.Join(ev.list(), ","), "follow.Run"))
}

// requirePMUCaps skips unless this process can open perf events and load BPF.
func requirePMUCaps(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		return
	}
	set := cap.GetProc()
	for _, v := range []cap.Value{cap.BPF, cap.PERFMON, cap.SYS_ADMIN, cap.SYS_RESOURCE} {
		if have, err := set.GetFlag(cap.Permitted, v); err != nil || !have {
			t.Skipf("needs %s in the permitted set (setcap the test binary)", v)
		}
	}
}

// Start hands the profilers the data source and drives the control: with a
// control but no tracker, the PMU monitor is built without one, and the
// control is run exactly once, after the profilers.
func TestStartWiresSourceAndControlSeparately(t *testing.T) {
	requirePMUCaps(t)
	ev := &events{}
	ctl := &fakeControl{ev: ev}
	defer func(f func(proctree.Config) (followHandle, error)) { startFollow = f }(startFollow)
	startFollow = func(proctree.Config) (followHandle, error) { return followHandle{src: nil, ctl: ctl}, nil }
	defer func(f func() (bool, error)) { inInitPIDNamespace = f }(inInitPIDNamespace)
	inInitPIDNamespace = func() (bool, error) { return true, nil }

	a, err := New(WithPID(os.Getpid()), WithFollowChildren(), WithPMU())
	require.NoError(t, err)
	require.NoError(t, a.Start(t.Context()))
	require.NotNil(t, a.pmuMonitor)
	require.Nil(t, a.followSrc)
	require.Equal(t, 1, ctl.runs)
	require.NoError(t, a.Close())
	require.Equal(t, 1, ctl.closes)
}

// tableProfiler is a slow profiler that also reports unwind-table stats.
type tableProfiler struct {
	slowProfiler
	st ehmaps.TrackerStats
}

func (p *tableProfiler) UnwindTableStats() ehmaps.TrackerStats { return p.st }

// The follow report sums poisoned commits and leaked leases over every
// profiler that keeps unwind tables.
func TestFollowReportSumsUnwindTableStats(t *testing.T) {
	ev := &events{}
	a := followAgent(t, &fakeControl{ev: ev}, ev)
	a.cpuProfiler = &tableProfiler{slowProfiler{name: "cpu", ev: ev}, ehmaps.TrackerStats{PoisonedCommits: 1, LeakedLeases: 2}}
	a.offcpuProfiler = &tableProfiler{slowProfiler{name: "offcpu", ev: ev}, ehmaps.TrackerStats{PoisonedCommits: 3}}
	var buf strings.Builder
	defer func(w io.Writer, f int) { log.SetOutput(w); log.SetFlags(f) }(log.Writer(), log.Flags())
	log.SetOutput(&buf)
	log.SetFlags(0)
	a.logFollowReport(0, nil, []any{a.cpuProfiler, a.offcpuProfiler})
	require.Contains(t, buf.String(), "follow: unwind tables: 4 poisoned commit(s), 2 leaked lease(s)")
}

// closingProfiler finishes an outstanding build in Close, the way a DWARF
// session joins its CFI worker, and that build counts a failure.
type closingProfiler struct {
	slowProfiler
	ctl *fakeControl
}

func (p *closingProfiler) Close() { p.ctl.countFailure(); p.slowProfiler.Close() }

// The report is printed after the profilers have joined their workers, so a
// failure counted while a profiler closes is in it.
func TestFollowReportIncludesFailuresCountedDuringProfilerClose(t *testing.T) {
	ev := &events{}
	ctl := &fakeControl{ev: ev}
	a := followAgent(t, ctl, ev)
	a.cpuProfiler = &closingProfiler{slowProfiler{name: "cpu", ev: ev}, ctl}
	var buf strings.Builder
	defer func(w io.Writer, f int) { log.SetOutput(w); log.SetFlags(f) }(log.Writer(), log.Flags())
	log.SetOutput(&buf)
	log.SetFlags(0)
	require.NoError(t, a.Close())
	require.Contains(t, buf.String(), "follow: failures: cfi=1 ")
}

type fakePMUPrinter struct{ calls []string }

func (f *fakePMUPrinter) PrintMetrics(systemWide, perPID bool) {
	f.calls = append(f.calls, fmt.Sprintf("plain %v %v", systemWide, perPID))
}
func (f *fakePMUPrinter) PrintMetricsRootFirst(root uint32) {
	f.calls = append(f.calls, fmt.Sprintf("rootfirst %d", root))
}

// Follow mode prints PMU metrics with the root first; without it the
// output is unchanged.
func TestPMUConsoleOutputIsRootFirstInFollowMode(t *testing.T) {
	a := &Agent{config: &Config{PID: 4000, FollowChildren: true}, followRoot: 4000}
	p := &fakePMUPrinter{}
	a.printPMU(p)
	require.Equal(t, []string{"rootfirst 4000"}, p.calls)

	a = &Agent{config: &Config{PID: 4000}}
	p = &fakePMUPrinter{}
	a.printPMU(p)
	require.Equal(t, []string{"plain false false"}, p.calls)
}
