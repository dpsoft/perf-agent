package test

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/pprof/profile"
	"github.com/stretchr/testify/require"
)

// followRun is one --follow-children capture of workers.py.
type followRun struct {
	out      string            // the agent's combined output
	roles    map[uint32]string // manifest: pid -> role
	root     uint32
	profile  *profile.Profile // nil when no profile output was asked
	exitCode int
}

type followOpts struct {
	agentArgs     []string // profiler selection and its flags
	profileFlag   string   // "--profile-output" or "--offcpu-output"; "" for none
	follow        bool
	exitRootAfter string             // passed to workers.py as --exit-root-after
	earlyWorker   string             // passed to workers.py as --early-worker
	duration      string             // the capture's --duration; 6s when empty
	before        func(t *testing.T) // runs once the workers exist
}

// followReady is what the agent logs once every profiler is built and the
// tracker is running: a process created after it is created after attach.
const followReady = "follow: delivering process lifecycle events to the profilers"

// runFollow starts workers.py, waits for its four workers, then runs the
// agent on the root. It creates the ready file (which starts the late worker)
// only once the agent has logged followReady, so that worker is created after
// every profiler attached and the tracker started delivering.
func runFollow(t *testing.T, o followOpts) followRun {
	t.Helper()
	agentPath := getAgentPath(t)
	requireBPFRunnable(t, agentPath)
	dir := t.TempDir()
	manifest, ready := filepath.Join(dir, "manifest"), filepath.Join(dir, "ready")

	args := []string{"workloads/python/workers.py", "20", manifest, ready}
	if o.exitRootAfter != "" {
		args = append(args, "--exit-root-after", o.exitRootAfter)
	}
	if o.earlyWorker != "" {
		args = append(args, "--early-worker", o.earlyWorker)
	}
	wl := exec.Command("python3", args...)
	wl.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, wl.Start())
	pgid := wl.Process.Pid
	// Every process the workload starts, including workers that outlive
	// the root and exec the rust workload, inherits this process group, so
	// killing the group is enough. Never signal manifest PIDs: they may have
	// been reaped and reused.
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = wl.Wait()
	})
	require.Eventually(t, func() bool {
		n := 0
		for _, role := range readManifest(t, manifest) {
			if role == "fork" || role == "spawn" {
				n++
			}
		}
		return n >= 4
	}, 15*time.Second, 50*time.Millisecond, "workers.py did not start its workers")
	if o.before != nil {
		o.before(t)
	}

	run := followRun{root: uint32(wl.Process.Pid)} //nolint:gosec // a pid
	duration := o.duration
	if duration == "" {
		duration = "6s"
	}
	agentArgs := append([]string{"--pid", strconv.Itoa(wl.Process.Pid), "--duration", duration}, o.agentArgs...)
	if o.follow {
		agentArgs = append(agentArgs, "--follow-children")
	}
	var profPath string
	if o.profileFlag != "" {
		profPath = filepath.Join(dir, "out.pb.gz")
		agentArgs = append(agentArgs, o.profileFlag, profPath)
	}
	agent := exec.Command(agentPath, agentArgs...)
	agent.Dir = dir
	pr, pw := io.Pipe()
	agent.Stdout, agent.Stderr = pw, pw
	require.NoError(t, agent.Start())

	var out strings.Builder
	var wg sync.WaitGroup
	var readySeen bool
	wg.Go(func() {
		sc := bufio.NewScanner(pr)
		created := false
		for sc.Scan() {
			line := sc.Text()
			out.WriteString(line + "\n")
			if !created && strings.Contains(line, followReady) {
				_ = os.WriteFile(ready, nil, 0o644)
				created = true
			}
		}
		readySeen = created
	})
	err := agent.Wait()
	_ = pw.Close()
	wg.Wait()
	if !o.follow {
		_ = os.WriteFile(ready, nil, 0o644)
	}
	run.out = out.String()
	if o.follow && !readySeen {
		t.Fatalf("the agent never logged %q, so the late worker was not started after attach:\n%s", followReady, run.out)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		run.exitCode = ee.ExitCode()
	} else {
		require.NoError(t, err, run.out)
	}
	run.roles = readManifest(t, manifest)
	if profPath != "" && run.exitCode == 0 {
		run.profile = parseProfile(t, profPath)
	}
	return run
}

func readManifest(t *testing.T, path string) map[uint32]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	roles := map[uint32]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		role, pidStr, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if pid, err := strconv.ParseUint(pidStr, 10, 32); err == nil {
			roles[uint32(pid)] = role
		}
	}
	return roles
}

// samplesByPID returns the total value of each pid label's samples.
func samplesByPID(p *profile.Profile) map[uint32]int64 {
	by := map[uint32]int64{}
	for _, s := range p.Sample {
		for _, v := range s.Label["pid"] {
			if pid, err := strconv.ParseUint(v, 10, 32); err == nil && len(s.Value) > 0 {
				by[uint32(pid)] += s.Value[0]
			}
		}
	}
	return by
}

func sampleHasFunction(s *profile.Sample, name string) bool {
	for _, loc := range s.Location {
		for _, ln := range loc.Line {
			if ln.Function != nil && strings.Contains(ln.Function.Name, name) {
				return true
			}
		}
	}
	return false
}

var followRows = []struct {
	name        string
	args        []string
	profileFlag string
	cpu         bool
}{
	{"fp-cpu", []string{"--unwind", "fp", "--profile", "--sample-rate", "999"}, "--profile-output", true},
	{"dwarf-cpu", []string{"--unwind", "dwarf", "--profile", "--sample-rate", "999"}, "--profile-output", true},
	{"dwarf-offcpu", []string{"--offcpu"}, "--offcpu-output", false},
	{"fp-offcpu", []string{"--unwind", "fp", "--offcpu"}, "--offcpu-output", false},
}

func TestFollowChildrenCoversWorkers(t *testing.T) {
	for _, row := range followRows {
		t.Run(row.name, func(t *testing.T) {
			r := runFollow(t, followOpts{
				agentArgs:   append(slices.Clone(row.args), "--tag", "env=followtest"),
				profileFlag: row.profileFlag, follow: true,
			})
			require.Zero(t, r.exitCode, r.out)
			by := samplesByPID(r.profile)
			for pid := range by {
				require.Contains(t, r.roles, pid, "pid %d sampled but not started by the workload", pid)
			}
			require.GreaterOrEqual(t, len(by), 3, "distinct pid labels: %v\n%s", by, r.out)
			late := false
			for pid := range by {
				late = late || r.roles[pid] == "late"
			}
			require.True(t, late, "the worker started after bootstrap was not sampled: %v %v", by, r.roles)
			for _, s := range r.profile.Sample {
				if pids := s.Label["pid"]; len(pids) > 0 {
					pid, _ := strconv.ParseUint(pids[0], 10, 32)
					require.NotEmpty(t, s.Label["comm"], "pid %s (%s) sampled without a comm label", pids[0], r.roles[uint32(pid)])
				}
			}
			require.Contains(t, strings.Join(r.profile.Comments, "\n"), "env=followtest", "the --tag was lost")
		})
	}
}

func TestFollowChildrenSeesShortLivedChild(t *testing.T) {
	for _, row := range followRows {
		if !row.cpu {
			continue
		}
		t.Run(row.name, func(t *testing.T) {
			r := runFollow(t, followOpts{agentArgs: row.args, profileFlag: row.profileFlag, follow: true})
			require.Zero(t, r.exitCode, r.out)
			for pid := range samplesByPID(r.profile) {
				if r.roles[pid] == "short" {
					return
				}
			}
			t.Fatalf("no short-lived child was sampled")
		})
	}
}

func TestFollowChildrenSamplesAfterRootDeath(t *testing.T) {
	for _, row := range followRows {
		if !row.cpu {
			continue
		}
		t.Run(row.name, func(t *testing.T) {
			r := runFollow(t, followOpts{
				agentArgs: row.args, profileFlag: row.profileFlag, follow: true, exitRootAfter: "2",
			})
			require.Zero(t, r.exitCode, "the agent must end at --duration after the root died\n%s", r.out)
			found := false
			for _, s := range r.profile.Sample {
				if len(s.Label["pid"]) == 0 || !sampleHasFunction(s, "cpu_intensive_work") {
					continue
				}
				pid, _ := strconv.ParseUint(s.Label["pid"][0], 10, 32)
				role := r.roles[uint32(pid)]
				if role == "fork" || role == "spawn" || role == "late" {
					require.Equal(t, []string{"rust-workload"}, s.Label["comm"], "comm not refreshed on exec")
					found = true
				}
			}
			require.True(t, found, "no cpu_intensive_work sample from a worker after the root died")
		})
	}
}

func TestPlainPIDStillRootOnly(t *testing.T) {
	r := runFollow(t, followOpts{
		agentArgs:   []string{"--unwind", "fp", "--profile", "--sample-rate", "999"},
		profileFlag: "--profile-output",
	})
	require.Zero(t, r.exitCode, r.out)
	require.NotEmpty(t, r.profile.Sample)
	for _, s := range r.profile.Sample {
		require.Empty(t, s.Label["pid"], "a pid label without --follow-children")
	}
	require.NotContains(t, r.out, "follow:")
}

var pmuPIDBlock = regexp.MustCompile(`=== PMU Metrics \(PID: (\d+)\) ===`)

func TestFollowChildrenPMU(t *testing.T) {
	var spinner *exec.Cmd
	r := runFollow(t, followOpts{
		agentArgs: []string{"--pmu"}, follow: true,
		before: func(t *testing.T) {
			spinner = exec.Command("python3", "-c", "import time\nend=time.time()+20\nwhile time.time()<end: pass")
			require.NoError(t, spinner.Start())
			t.Cleanup(func() { _ = spinner.Process.Kill(); _ = spinner.Wait() })
		},
	})
	require.Zero(t, r.exitCode, r.out)
	var pids []uint32
	for _, m := range pmuPIDBlock.FindAllStringSubmatch(r.out, -1) {
		pid, _ := strconv.ParseUint(m[1], 10, 32)
		pids = append(pids, uint32(pid))
	}
	require.NotEmpty(t, pids, r.out)
	require.Equal(t, r.root, pids[0], "the root's block is not first: %v", pids)
	workers := 0
	for _, pid := range pids {
		require.NotEqual(t, uint32(spinner.Process.Pid), pid, "an unrelated process was measured") //nolint:gosec // a pid
		if role := r.roles[pid]; role == "fork" || role == "spawn" || role == "late" {
			workers++
		}
	}
	require.GreaterOrEqual(t, workers, 2, "PMU blocks: %v", pids)
}

func TestFollowChildrenPerfDataHasChildCommAndMmap(t *testing.T) {
	requireTool(t, "perf")
	dir := t.TempDir()
	data := filepath.Join(dir, "follow.perf.data")
	r := runFollow(t, followOpts{
		agentArgs: []string{"--unwind", "fp", "--profile", "--sample-rate", "999", "--perf-data-output", data},
		follow:    true,
	})
	require.Zero(t, r.exitCode, r.out)
	out, err := exec.Command("perf", "script", "-i", data, "-F", "pid,comm,ip,sym").CombinedOutput()
	require.NoError(t, err, string(out))
	// perf script prints "comm pid" on a sample's first line and its
	// call chain, "ip sym", indented on the lines after it.
	worker := false
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			worker = false
			if len(f) >= 2 {
				pid, err := strconv.ParseUint(f[1], 10, 32)
				role := r.roles[uint32(pid)]
				worker = err == nil && f[0] == "python3" && (role == "fork" || role == "spawn" || role == "late")
			}
			continue
		}
		if worker && len(f) >= 2 && !strings.Contains(f[1], "unknown") {
			return
		}
	}
	t.Fatalf("no worker sample with its comm and a resolved symbol in perf script:\n%s", firstLines(string(out), 20))
}

func TestFollowChildrenReportPrinted(t *testing.T) {
	r := runFollow(t, followOpts{agentArgs: []string{"--unwind", "fp", "--profile"}, profileFlag: "--profile-output", follow: true})
	require.Zero(t, r.exitCode, r.out)
	for _, want := range []string{"follow: followed processes:", "follow: bootstrap:", "follow: overflow:"} {
		require.Contains(t, r.out, want)
	}
}

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	return strings.Join(lines[:min(n, len(lines))], "\n") + fmt.Sprintf("\n... (%d bytes)", len(s))
}

// A worker that exits long before the capture ends (more than the 5 s its
// lifecycle state is retained) still has its native frames symbolized: the
// CPU profilers symbolize at collect, after the capture, so an exit must not
// drop the mappings they need then. Python names are not asserted: the CPU
// path reads them from the live process at collect, so a process gone by
// then shows python:0x... frames, as for an exited --pid target.
func TestFollowChildrenSymbolizesAWorkerThatExitedEarly(t *testing.T) {
	for _, row := range followRows {
		if !row.cpu {
			continue
		}
		t.Run(row.name, func(t *testing.T) {
			r := runFollow(t, followOpts{
				agentArgs: row.args, profileFlag: row.profileFlag, follow: true,
				earlyWorker: "3", duration: "14s",
			})
			require.Zero(t, r.exitCode, r.out)
			var early uint32
			for pid, role := range r.roles {
				if role == "early" {
					early = pid
				}
			}
			require.NotZero(t, early, "the early worker never started")
			samples, named := 0, 0
			for _, s := range r.profile.Sample {
				if len(s.Label["pid"]) == 0 || s.Label["pid"][0] != strconv.FormatUint(uint64(early), 10) {
					continue
				}
				samples++
				if sampleHasFunction(s, "_PyEval_EvalFrameDefault") {
					named++
				}
			}
			require.NotZero(t, samples, "the early worker was not sampled")
			require.NotZero(t, named, "none of the early worker's %d samples has a resolved native frame", samples)
		})
	}
}
