package test

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"math"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The --gpu-max-workers end-to-end tests: the real perf-agent binary, and
// GPU-free stub workers (shim/perfagent-gpu-stub) that ask for a grant exactly
// as the CUPTI adapter does, started by workloads/gpustub/workers.sh under one
// followed root.

// quotaWorkers is one workers.sh tree.
type quotaWorkers struct {
	root int
	out  string // OUTDIR: go files, stub logs and their timings
}

type quotaWorkerOpts struct {
	n, launches, lingerMS int
	waves                 int
	recycleS, totalS      int
	env                   []string // e.g. PERFAGENT_GPU_ACTIVATION=grant
}

func stubPath(t *testing.T) string {
	t.Helper()
	// PERFAGENT_TEST_STUB points the tests at another stub build, e.g. one
	// from before grant mode existed, to watch them fail.
	p, err := filepath.Abs(cmp.Or(os.Getenv("PERFAGENT_TEST_STUB"), "../shim/perfagent-gpu-stub"))
	require.NoError(t, err)
	if _, err := os.Stat(p); err != nil {
		t.Skipf("build the stub first (make -C shim perfagent-gpu-stub): %v", err)
	}
	return p
}

// requireQuotaKernel skips below Linux 6.5, which quota mode refuses.
func requireQuotaKernel(t *testing.T) {
	t.Helper()
	var u syscall.Utsname
	require.NoError(t, syscall.Uname(&u))
	var b strings.Builder
	for _, c := range u.Release {
		if c == 0 {
			break
		}
		b.WriteByte(byte(c))
	}
	var major, minor int
	if _, err := fmt.Sscanf(b.String(), "%d.%d", &major, &minor); err != nil {
		t.Skipf("cannot read the kernel release %q", b.String())
	}
	if major < 6 || (major == 6 && minor < 5) {
		t.Skipf("--gpu-max-workers needs Linux 6.5 or newer; this is %s", b.String())
	}
}

func startQuotaWorkers(t *testing.T, stub string, o quotaWorkerOpts) quotaWorkers {
	t.Helper()
	out := t.TempDir()
	args := []string{"workloads/gpustub/workers.sh", stub, out, strconv.Itoa(o.n), strconv.Itoa(o.launches),
		strconv.Itoa(o.lingerMS), strconv.Itoa(max(o.waves, 1))}
	if o.recycleS > 0 {
		args = append(args, strconv.Itoa(o.recycleS), strconv.Itoa(o.totalS))
	}
	cmd := exec.Command("/bin/sh", args...)
	cmd.Env = append(os.Environ(), o.env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	pgid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return quotaWorkers{root: cmd.Process.Pid, out: out}
}

func (w quotaWorkers) release(t *testing.T, wave int) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(w.out, fmt.Sprintf("go%d", wave)), nil, 0o644))
}

// logs returns every stub log of a wave (0: all waves), by file name.
func (w quotaWorkers) logs(t *testing.T, wave int) map[string]string {
	t.Helper()
	pat := "w*.log"
	if wave > 0 {
		pat = fmt.Sprintf("w%d-*.log", wave)
	}
	files, err := filepath.Glob(filepath.Join(w.out, pat))
	require.NoError(t, err)
	out := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		out[filepath.Base(f)] = string(b)
	}
	return out
}

// countGrant counts the stub logs of a wave whose activation line reports r.
func (w quotaWorkers) countGrant(t *testing.T, wave int, r string) int {
	n := 0
	for _, l := range w.logs(t, wave) {
		if strings.Contains(l, "grant="+r+"\n") {
			n++
		}
	}
	return n
}

// waitLogs waits until n stub logs of a wave have their activation line.
func (w quotaWorkers) waitLogs(t *testing.T, wave, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		c := 0
		for _, l := range w.logs(t, wave) {
			if strings.Contains(l, " activation=") {
				c++
			}
		}
		return c >= n
	}, 20*time.Second, 50*time.Millisecond, "the stubs never reported their activation")
}

// agentRun is one perf-agent run.
type agentRun struct {
	out      string
	exitCode int
}

// runQuotaAgent runs perf-agent on root with --gpu on the stub, calling ready
// once the agent logged followReady (the endpoints are served from then on).
func runQuotaAgent(t *testing.T, stub string, root int, duration string, extra []string, ready func()) agentRun {
	t.Helper()
	agentPath := getAgentPath(t)
	args := append([]string{"--pid", strconv.Itoa(root), "--follow-children", "--gpu", "--gpu-shim", stub,
		"--duration", duration}, extra...)
	cmd := exec.Command(agentPath, args...)
	cmd.Dir = t.TempDir()
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	require.NoError(t, cmd.Start())
	var out strings.Builder
	var wg sync.WaitGroup
	wg.Go(func() {
		sc := bufio.NewScanner(pr)
		called := false
		for sc.Scan() {
			line := sc.Text()
			out.WriteString(line + "\n")
			if !called && strings.Contains(line, followReady) && ready != nil {
				called = true
				ready()
			}
		}
	})
	err := cmd.Wait()
	_ = pw.Close()
	wg.Wait()
	run := agentRun{out: out.String()}
	if ee, ok := err.(*exec.ExitError); ok {
		run.exitCode = ee.ExitCode()
	} else {
		require.NoError(t, err, run.out)
	}
	return run
}

var quotaFieldRE = regexp.MustCompile(`(\w+)=(\S+)`)

// gpuWorkers parses the report's gpu_workers line.
func gpuWorkers(t *testing.T, out string) map[string]string {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		if _, rest, ok := strings.Cut(line, "follow: gpu_workers: "); ok {
			fields := map[string]string{}
			for _, m := range quotaFieldRE.FindAllStringSubmatch(rest, -1) {
				fields[m[1]] = m[2]
			}
			return fields
		}
	}
	t.Fatalf("no gpu_workers line in the report:\n%s", out)
	return nil
}

func num(t *testing.T, f map[string]string, k string) int {
	t.Helper()
	n, err := strconv.Atoi(f[k])
	require.NoError(t, err, "field %s=%q", k, f[k])
	return n
}

func quotaPrereqs(t *testing.T) string {
	t.Helper()
	requireBPFRunnable(t, getAgentPath(t))
	requireQuotaKernel(t)
	return stubPath(t)
}

var grantEnv = []string{"PERFAGENT_GPU_ACTIVATION=grant"}

func TestQuotaCountFourOfSixteenStubWorkers(t *testing.T) {
	stub := quotaPrereqs(t)
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 16, launches: 20, lingerMS: 8000, env: grantEnv})
	run := runQuotaAgent(t, stub, w.root, "6s", []string{"--gpu-max-workers=4"}, func() { w.release(t, 1) })
	require.Zero(t, run.exitCode, run.out)
	f := gpuWorkers(t, run.out)
	assert.Equal(t, 4, num(t, f, "granted"), run.out)
	assert.Equal(t, 12, num(t, f, "denied"), run.out)
	assert.Equal(t, 4, num(t, f, "charged"), run.out)
	w.waitLogs(t, 1, 16)
	assert.Equal(t, 4, w.countGrant(t, 1, "granted"))
	assert.Equal(t, 12, w.countGrant(t, 1, "denied"))
}

func TestQuotaPercentTenOfSixtyFour(t *testing.T) {
	stub := quotaPrereqs(t)
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 64, launches: 5, lingerMS: 10000, env: grantEnv})
	run := runQuotaAgent(t, stub, w.root, "8s", []string{"--gpu-max-workers=10%"}, func() { w.release(t, 1) })
	require.Zero(t, run.exitCode, run.out)
	f := gpuWorkers(t, run.out)
	assert.Equal(t, 7, num(t, f, "granted"), run.out)
	assert.Equal(t, 64, num(t, f, "live"), run.out)
	assert.Equal(t, 7, num(t, f, "target"), run.out)
}

// grantedIntervals reads every granted stub's lifetime from workers.sh's
// timing files. A stub still running has no end yet and counts as open to the
// end of time; a granted stub without a start record, or a malformed record,
// fails the test rather than being left out.
func (w quotaWorkers) grantedIntervals(t *testing.T) [][2]int64 {
	t.Helper()
	var out [][2]int64
	for name, l := range w.logs(t, 0) {
		if !strings.Contains(l, "grant=granted\n") {
			continue
		}
		base := filepath.Join(w.out, strings.TrimSuffix(name, ".log"))
		b, err := os.ReadFile(base + ".t0")
		require.NoError(t, err, "granted stub %s has no start record", name)
		t0, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		require.NoError(t, err, "granted stub %s: start record %q", name, b)
		end := int64(math.MaxInt64)
		if b, err := os.ReadFile(base + ".t"); err == nil {
			var s0, s1 int64
			_, err := fmt.Sscanf(string(b), "%d %d", &s0, &s1)
			require.NoError(t, err, "granted stub %s: timing record %q", name, b)
			end = s1
		}
		out = append(out, [2]int64{t0, end})
	}
	return out
}

// maxOverlap is the largest number of intervals open at once, each shortened
// at its end by slack: the shell records a worker's end only after reaping it,
// while the agent may already have granted its slot to a newcomer.
func maxOverlap(iv [][2]int64, slack int64) int {
	type ev struct {
		at int64
		d  int
	}
	var evs []ev
	for _, x := range iv {
		end := x[1]
		if end != math.MaxInt64 {
			end -= slack
		}
		if end <= x[0] {
			continue
		}
		evs = append(evs, ev{x[0], 1}, ev{end, -1})
	}
	slices.SortFunc(evs, func(a, b ev) int {
		if a.at != b.at {
			if a.at < b.at {
				return -1
			}
			return 1
		}
		return a.d - b.d // ends before starts at the same instant
	})
	cur, best := 0, 0
	for _, e := range evs {
		cur += e.d
		best = max(best, cur)
	}
	return best
}

func TestQuotaRecycleMovesGrants(t *testing.T) {
	stub := quotaPrereqs(t)
	// 8 slots, each worker living about 2 s, for 10 s: grants must move to
	// new workers as old ones die, never more than 4 active at once.
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 8, launches: 10, lingerMS: 2000, recycleS: 2, totalS: 10, env: grantEnv})
	run := runQuotaAgent(t, stub, w.root, "12s", []string{"--gpu-max-workers=4"}, func() { w.release(t, 1) })
	require.Zero(t, run.exitCode, run.out)
	f := gpuWorkers(t, run.out)
	assert.Greater(t, num(t, f, "granted"), 4, "grants never moved: %s", run.out)
	assert.Positive(t, num(t, f, "released_dead"), run.out)
	assert.LessOrEqual(t, num(t, f, "charged"), 4, run.out)
	iv := w.grantedIntervals(t)
	require.NotEmpty(t, iv)
	assert.LessOrEqual(t, maxOverlap(iv, int64(300*time.Millisecond)), 4,
		"more than 4 granted workers were alive at once")
}

func TestRestartChargesGrantedWorkersBeforeServing(t *testing.T) {
	stub := quotaPrereqs(t)
	// Wave 1: 4 workers granted by agent A, still running after A stops.
	// Wave 2: 4 new workers, started under agent B.
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 4, launches: 5, lingerMS: 25000, waves: 2, env: grantEnv})
	runA := runQuotaAgent(t, stub, w.root, "4s", []string{"--gpu-max-workers=4"}, func() { w.release(t, 1) })
	require.Zero(t, runA.exitCode, runA.out)
	require.Equal(t, 4, num(t, gpuWorkers(t, runA.out), "granted"), runA.out)

	runB := runQuotaAgent(t, stub, w.root, "5s", []string{"--gpu-max-workers=4"}, func() { w.release(t, 2) })
	require.Zero(t, runB.exitCode, runB.out)
	f := gpuWorkers(t, runB.out)
	assert.Equal(t, 4, num(t, f, "unknown"), runB.out)
	assert.Equal(t, 4, num(t, f, "charged"), runB.out)
	assert.Zero(t, num(t, f, "granted"), runB.out)
	w.waitLogs(t, 2, 4)
	assert.Equal(t, 4, w.countGrant(t, 2, "denied"), "a new worker was granted while the restarted agent was exhausted")
}

func TestQuotaRefusesWhenAnotherCollectorOwnsTheEndpoint(t *testing.T) {
	stub := quotaPrereqs(t)
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 1, launches: 1, lingerMS: 15000, env: grantEnv})
	var second agentRun
	runA := runQuotaAgent(t, stub, w.root, "8s", []string{"--gpu-max-workers=4"}, func() {
		w.release(t, 1)
		second = runQuotaAgent(t, stub, w.root, "2s", []string{"--gpu-max-workers=4"}, nil)
	})
	require.Zero(t, runA.exitCode, runA.out)
	assert.NotZero(t, second.exitCode, second.out)
	assert.Contains(t, second.out, "another collector owns the GPU grant or enroll endpoint for this shim")
}

func TestGrantShimWithoutQuotaIsDormant(t *testing.T) {
	stub := quotaPrereqs(t)
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 4, launches: 20, lingerMS: 6000, env: grantEnv})
	run := runQuotaAgent(t, stub, w.root, "4s", nil, func() { w.release(t, 1) })
	require.Zero(t, run.exitCode, run.out)
	assert.NotContains(t, run.out, "gpu_workers:", "no quota, no quota report")
	w.waitLogs(t, 1, 4)
	assert.Equal(t, 4, w.countGrant(t, 1, "no-listener"), "a grant-mode worker activated without a grant endpoint")
}

func TestAlwaysModeWorkersAreNoncompliant(t *testing.T) {
	stub := quotaPrereqs(t)
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 3, launches: 20, lingerMS: 6000})
	run := runQuotaAgent(t, stub, w.root, "5s", []string{"--gpu-max-workers=4"}, func() { w.release(t, 1) })
	require.Zero(t, run.exitCode, run.out)
	f := gpuWorkers(t, run.out)
	assert.Equal(t, 3, num(t, f, "noncompliant"), run.out)
	assert.Zero(t, num(t, f, "charged"), run.out)
}

// An always-mode worker under a collector without a quota does no health
// work at all: the probe is not attached and the stub never checks.
func TestAlwaysModeNoQuotaEmitsNoHealth(t *testing.T) {
	stub := quotaPrereqs(t)
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 2, launches: 20, lingerMS: 0})
	run := runQuotaAgent(t, stub, w.root, "4s", nil, func() { w.release(t, 1) })
	require.Zero(t, run.exitCode, run.out)
	require.Eventually(t, func() bool {
		n := 0
		for _, l := range w.logs(t, 1) {
			if strings.Contains(l, "health_checks=0") {
				n++
			}
		}
		return n == 2
	}, 10*time.Second, 100*time.Millisecond, "an always-mode worker did health work")
}

// workerLine finds the report's gpu_worker line for pid.
func workerLine(out string, pid int) string {
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, fmt.Sprintf("follow: gpu_worker: pid=%d ", pid)) {
			return line
		}
	}
	return ""
}

// stubPIDs are the pids the stub logs reported.
func (w quotaWorkers) stubPIDs(t *testing.T) []int {
	t.Helper()
	re := regexp.MustCompile(`stub: pid=(\d+)`)
	var out []int
	for _, l := range w.logs(t, 0) {
		if m := re.FindStringSubmatch(l); m != nil {
			n, _ := strconv.Atoi(m[1])
			out = append(out, n)
		}
	}
	return out
}

// A granted worker that never launches a kernel and reports a CUPTI enable
// failure still shows up in the report, from its health record alone.
func TestGrantedWorkerWithNoBatchesReportsEnableFailure(t *testing.T) {
	stub := quotaPrereqs(t)
	env := append([]string{"PERFAGENT_STUB_HEALTH_ENABLE_FAILED=1"}, grantEnv...)
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 1, launches: 0, lingerMS: 10000, env: env})
	run := runQuotaAgent(t, stub, w.root, "5s", []string{"--gpu-max-workers=1"}, func() { w.release(t, 1) })
	require.Zero(t, run.exitCode, run.out)
	pids := w.stubPIDs(t)
	require.Len(t, pids, 1, "the stub did not log its pid")
	line := workerLine(run.out, pids[0])
	require.NotEmpty(t, line, "no gpu_worker line for the granted stub:\n%s", run.out)
	assert.Contains(t, line, "enable_failed=1")
	assert.Contains(t, line, "state=granted")
}

// A collector that replaces another between two health checks still gets the
// worker's cumulative health: the worker refreshes it every 5 s while the
// probe is attached, and the new collector adopts it from that record.
func TestHealthReachesReplacementCollector(t *testing.T) {
	stub := quotaPrereqs(t)
	env := append([]string{"PERFAGENT_STUB_HEALTH_ENABLE_FAILED=1"}, grantEnv...)
	w := startQuotaWorkers(t, stub, quotaWorkerOpts{n: 1, launches: 0, lingerMS: 25000, env: env})
	runA := runQuotaAgent(t, stub, w.root, "3s", []string{"--gpu-max-workers=1"}, func() { w.release(t, 1) })
	require.Zero(t, runA.exitCode, runA.out)
	runB := runQuotaAgent(t, stub, w.root, "7s", []string{"--gpu-max-workers=1"}, nil)
	require.Zero(t, runB.exitCode, runB.out)
	pids := w.stubPIDs(t)
	require.Len(t, pids, 1)
	line := workerLine(runB.out, pids[0])
	require.NotEmpty(t, line, "the replacement collector never received the worker's health:\n%s", runB.out)
	assert.Contains(t, line, "enable_failed=1")
	assert.Equal(t, 1, num(t, gpuWorkers(t, runB.out), "adopted"), runB.out)
}

// The overlap check sees an excess among workers that have not finished:
// five granted lifetimes, open at once, none with a recorded end.
func TestMaxOverlapCountsUnfinishedLifetimes(t *testing.T) {
	open := int64(math.MaxInt64)
	iv := [][2]int64{{100, open}, {200, open}, {300, open}, {400, 5000}, {500, open}}
	require.Equal(t, 5, maxOverlap(iv, 300))
	// Ends that fall within the slack of a later start do not overlap it.
	require.Equal(t, 1, maxOverlap([][2]int64{{0, 1100}, {1000, 2000}}, 300))
}

// Five granted workers still running (a start record, no end yet) are all
// counted, so an excess among recycled grants cannot hide behind workers
// that have not exited.
func TestGrantedIntervalsIncludeRunningWorkers(t *testing.T) {
	w := quotaWorkers{out: t.TempDir()}
	for i := range 5 {
		base := filepath.Join(w.out, fmt.Sprintf("w1-%d-1", i))
		require.NoError(t, os.WriteFile(base+".log", []byte("stub: pid=1 activation=grant grant=granted\n"), 0o644))
		require.NoError(t, os.WriteFile(base+".t0", []byte(strconv.Itoa(1000+i)+"\n"), 0o644))
	}
	iv := w.grantedIntervals(t)
	require.Len(t, iv, 5)
	require.Equal(t, 5, maxOverlap(iv, 300), "running granted workers were left out")
}
