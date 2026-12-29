package main

import (
	"fmt"
	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/metrics"
	"github.com/dpsoft/perf-agent/perfagent"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// unresolvablePID returns a pid whose /proc/<pid>/comm cannot be read, so
// readProcessName must fall back to the "pid<N>" form these tests are about.
//
// It used to be the literal 1234. Whether a pid resolves to a process name is
// a property of the MACHINE, not of the code under test: on a GitHub arm64
// runner pid 1234 is dockerd, so the name came out "dockerd-202610032257-..."
// and the assertion failed the first time ./... ran the root package. It had
// never run in CI before (#183).
//
// Walking down from pid_max rather than trusting a big-looking constant: the
// highest pids are the least likely to be allocated, and a free one is
// confirmed here instead of assumed.
func unresolvablePID(t *testing.T) int {
	t.Helper()

	pidMax := 1 << 22
	if b, err := os.ReadFile("/proc/sys/kernel/pid_max"); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && v > 1 {
			pidMax = v
		}
	}
	for pid := pidMax - 1; pid > 1 && pid > pidMax-10000; pid-- {
		if _, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err != nil {
			return pid
		}
	}
	t.Fatalf("every pid below pid_max=%d resolves to a process; cannot exercise the "+
		"unresolvable-pid fallback", pidMax)
	return 0
}

func TestFlamegraphPathFollowsTheExistingAutoNamingConvention(t *testing.T) {
	// --flamegraph-output auto must name its file exactly the way
	// --pmu-output auto and the default profile names do, so the three
	// artifacts of one run sort together.
	oldPID, oldAll := *flagPID, *flagAll
	t.Cleanup(func() { *flagPID, *flagAll = oldPID, oldAll })

	*flagPID, *flagAll = 0, true
	auto := flamegraphPath("auto", "on-cpu")
	assert.True(t, strings.HasSuffix(auto, "-on-cpu.html"), "got %q", auto)
	assert.Equal(t, generateOutputName(0, true, "on-cpu", "html"), auto)

	pid := unresolvablePID(t)
	*flagPID, *flagAll = pid, false
	perPID := flamegraphPath("auto", "off-cpu")
	assert.True(t, strings.HasPrefix(perPID, fmt.Sprintf("pid%d-", pid)), "got %q", perPID)
	assert.True(t, strings.HasSuffix(perPID, "-off-cpu.html"), "got %q", perPID)
}

func TestFlamegraphPathPassesAnExplicitPathThrough(t *testing.T) {
	assert.Equal(t, "/tmp/x.html", flamegraphPath("/tmp/x.html", "on-cpu"))
	assert.Equal(t, "", flamegraphPath("", "on-cpu"), "unset means no flame graph")
}

func TestGenerateOutputNameShapes(t *testing.T) {
	assert.Regexp(t, `^\d{12}-on-cpu\.html$`, generateOutputName(0, true, "on-cpu", "html"))
	pid := unresolvablePID(t)
	assert.Regexp(t,
		fmt.Sprintf(`^pid%d-\d{12}-off-cpu\.pb\.gz$`, pid),
		generateOutputName(pid, false, "off-cpu", "pb.gz"))
}

func TestFollowChildrenFlagReachesTheConfig(t *testing.T) {
	defer func(p int, f, m bool) { *flagPID, *flagFollowChildren, *flagPMU = p, f, m }(*flagPID, *flagFollowChildren, *flagPMU)
	*flagPID, *flagFollowChildren, *flagPMU = 1, true, true
	cfg := perfagent.DefaultConfig()
	for _, o := range buildOptions() {
		o(cfg)
	}
	if !cfg.FollowChildren {
		t.Fatal("--follow-children did not set Config.FollowChildren")
	}
}

func TestMainParsesGPUMaxWorkers(t *testing.T) {
	for _, tc := range []struct {
		spec             string
		min, max, ledger int
		want             gpuquota.Limit
		wantLedger       int
		err              string
	}{
		{spec: "4", want: gpuquota.Limit{Count: 4}},
		{spec: "10%", min: 1, max: 8, want: gpuquota.Limit{Percent: 10, Min: 1, Max: 8}},
		{spec: "10%", want: gpuquota.Limit{Percent: 10}},
		{spec: "4", ledger: 128, want: gpuquota.Limit{Count: 4}, wantLedger: 128},
		{spec: "4", min: 1, err: "--gpu-max-workers-min and --gpu-max-workers-max need a percentage"},
		{spec: "", max: 3, err: "--gpu-max-workers-min and --gpu-max-workers-max need --gpu-max-workers"},
		{spec: "", ledger: 10, err: "--gpu-max-workers-ledger needs --gpu-max-workers"},
		{spec: "x", err: "--gpu-max-workers"},
	} {
		opts, err := gpuMaxWorkersOptions(tc.spec, tc.min, tc.max, tc.ledger)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q min=%d max=%d ledger=%d: err %v, want %q", tc.spec, tc.min, tc.max, tc.ledger, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.spec, err)
			continue
		}
		cfg := perfagent.DefaultConfig()
		for _, o := range opts {
			o(cfg)
		}
		if cfg.GPUMaxWorkers == nil || *cfg.GPUMaxWorkers != tc.want {
			t.Errorf("%q: GPUMaxWorkers %+v, want %+v", tc.spec, cfg.GPUMaxWorkers, tc.want)
		}
		if cfg.GPUMaxWorkersLedger != tc.wantLedger {
			t.Errorf("%q: ledger %d, want %d", tc.spec, cfg.GPUMaxWorkersLedger, tc.wantLedger)
		}
	}
	if opts, err := gpuMaxWorkersOptions("", 0, 0, 0); err != nil || len(opts) != 0 {
		t.Errorf("no flags: %d options, %v", len(opts), err)
	}
}

// --pmu-output picks its format by extension: JSON for .json, text for
// anything else, which keeps auto-named .txt files as they were.
func TestPMUExporterByExtension(t *testing.T) {
	var w strings.Builder
	if _, ok := pmuExporter("out/run.json", false, &w).(*metrics.PMUJSONExporter); !ok {
		t.Error(".json did not select the JSON exporter")
	}
	for _, path := range []string{"", "run.txt", "run.JSON.txt", "run"} {
		if _, ok := pmuExporter(path, true, &w).(*metrics.ConsoleExporter); !ok {
			t.Errorf("%q did not select the console exporter", path)
		}
	}
	if c := pmuExporter("run.txt", true, &w).(*metrics.ConsoleExporter); !c.PerPID || c.Writer != &w {
		t.Errorf("console exporter = %+v", c)
	}
}
