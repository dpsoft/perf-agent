package proctree

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cilium/ebpf/ringbuf"
	"github.com/stretchr/testify/require"
)

// lifecycleProc drives testdata/lifecycle.c: it collects "role=<name>
// pid=<n>" lines and advances the workload one phase per step().
type lifecycleProc struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser

	mu    sync.Mutex
	cond  *sync.Cond
	roles map[string][]int
	done  bool
}

func requireTool(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("needs %s", name)
	}
}

func buildLifecycle(t *testing.T) string {
	t.Helper()
	requireTool(t, "cc")
	bin := filepath.Join(t.TempDir(), "lifecycle")
	out, err := exec.Command("cc", "-O1", "-pthread", "-o", bin, "testdata/lifecycle.c", "-ldl").CombinedOutput()
	require.NoError(t, err, "build lifecycle.c: %s", out)
	return bin
}

func startLifecycle(t *testing.T, mode string, n int, extra ...string) *lifecycleProc {
	t.Helper()
	bin := buildLifecycle(t)
	args := append([]string{mode, strconv.Itoa(n)}, extra...)
	cmd := exec.Command(bin, args...)
	// Its own process group: some modes end with kill(0, SIGKILL), which
	// must reach their descendants and never this test binary.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	p := &lifecycleProc{t: t, cmd: cmd, stdin: stdin, roles: map[string][]int{}}
	p.cond = sync.NewCond(&p.mu)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			var name string
			var pid int
			for f := range strings.FieldsSeq(sc.Text()) {
				if v, ok := strings.CutPrefix(f, "role="); ok {
					name = v
				} else if v, ok := strings.CutPrefix(f, "pid="); ok {
					pid, _ = strconv.Atoi(v)
				}
			}
			p.mu.Lock()
			p.roles[name] = append(p.roles[name], pid)
			p.cond.Broadcast()
			p.mu.Unlock()
		}
		p.mu.Lock()
		p.done = true
		p.cond.Broadcast()
		p.mu.Unlock()
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		// The group, so children a mode leaves sleeping go with it.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return p
}

// role waits for the first announcement of name and returns its pid.
func (p *lifecycleProc) role(name string) int {
	p.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	timer := time.AfterFunc(30*time.Second, func() { p.mu.Lock(); p.cond.Broadcast(); p.mu.Unlock() })
	defer timer.Stop()
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.roles[name]) == 0 {
		if p.done || time.Now().After(deadline) {
			p.t.Fatalf("lifecycle never announced role %q (seen %v)", name, p.roles)
		}
		p.cond.Wait()
	}
	return p.roles[name][0]
}

func (p *lifecycleProc) all(name string) []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.roles[name]...)
}

func (p *lifecycleProc) step() {
	p.t.Helper()
	_, err := io.WriteString(p.stdin, "\n")
	require.NoError(p.t, err)
}

func (p *lifecycleProc) wait() {
	p.t.Helper()
	_ = p.stdin.Close()
	_ = p.cmd.Wait()
}

// trackRoot loads the tracker rooted at root, attaches it and bootstraps.
func trackRoot(t *testing.T, root int) (*kernelTree, BootstrapResult) {
	t.Helper()
	kt, err := loadKernelTree(uint32(root))
	require.NoError(t, err)
	t.Cleanup(func() { _ = kt.close() })
	require.NoError(t, kt.attachLifecycle())
	res, err := bootstrap(kt, uint32(root))
	require.NoError(t, err)
	return kt, res
}

// member is one followed generation as the tests read it: the key's start
// time with the value's fields.
type member struct {
	StartNs     uint64
	CreatorTgid uint32
	ExecRev     uint32
}

// followed finds pid's generation by scanning the map. Tests know PIDs, not
// start times; production code looks up an exact Gen. Two generations of one
// TGID at once fail the test, since none of these workloads recycles PIDs.
func followed(t *testing.T, kt *kernelTree, pid int) (member, bool) {
	t.Helper()
	snap, err := kt.snapshot()
	require.NoError(t, err)
	var m member
	found := 0
	for g, v := range snap {
		if g.TGID == uint32(pid) {
			m = member{StartNs: g.StartNS, CreatorTgid: v.CreatorTgid, ExecRev: v.ExecRev}
			found++
		}
	}
	require.LessOrEqual(t, found, 1, "pid %d has %d generations in followed", pid, found)
	return m, found == 1
}

func mustStats(t *testing.T, kt *kernelTree) kernelStats {
	t.Helper()
	st, err := kt.stats()
	require.NoError(t, err)
	return st
}

func gone(pid int) bool {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	// A zombie still has /proc; its state field is Z.
	rest := raw[bytes.LastIndexByte(raw, ')')+2:]
	return len(rest) > 0 && rest[0] == 'Z'
}

const evOverflow = 4

type proctreeEvent = proctreeProctreeEvent

// drainOverflow reads every record now in proctree_events and returns the
// EV_OVERFLOW ones.
func drainOverflow(t *testing.T, kt *kernelTree) []proctreeEvent {
	t.Helper()
	rd, err := ringbuf.NewReader(kt.objs.ProctreeEvents)
	require.NoError(t, err)
	defer rd.Close()
	// Set before the first Read, never while one is blocked.
	rd.SetDeadline(time.Now().Add(200 * time.Millisecond))
	var out []proctreeEvent
	for {
		rec, err := rd.Read()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return out
		}
		require.NoError(t, err)
		var ev proctreeEvent
		require.NoError(t, binary.Read(bytes.NewReader(rec.RawSample), binary.NativeEndian, &ev))
		if ev.Kind == evOverflow {
			out = append(out, ev)
		}
	}
}

func commString(c [16]int8) string {
	b := make([]byte, 0, len(c))
	for _, v := range c {
		if v == 0 {
			break
		}
		b = append(b, byte(v))
	}
	return string(b)
}

func TestLifecycleLeaderExitKeepsGroup(t *testing.T) {
	requireTrackerCaps(t)
	p := startLifecycle(t, "leader-exit", 0)
	tgid := p.role("leader")
	kt, _ := trackRoot(t, tgid)

	p.step()
	child := p.role("child")
	_, ok := followed(t, kt, tgid)
	require.True(t, ok, "the group survives its leader")
	v, ok := followed(t, kt, child)
	require.True(t, ok)
	require.Equal(t, uint32(tgid), v.CreatorTgid)

	p.step()
	p.role("childgone")
	before := mustStats(t, kt).ExitDeleted
	p.step()
	p.wait()
	require.Eventually(t, func() bool { _, ok := followed(t, kt, tgid); return !ok }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, before+1, mustStats(t, kt).ExitDeleted)
}

// Every thread exiting after the group's last decrement can see live == 0,
// so the exit program may run its delete path more than once per group.
// Only the successful delete reports: exactly one ExitDeleted per process.
func TestLifecycleGroupExitCountsOnce(t *testing.T) {
	requireTrackerCaps(t)
	const n = 64
	p := startLifecycle(t, "group-exit", n)
	root := p.role("root")
	kt, _ := trackRoot(t, root)
	before := mustStats(t, kt).ExitDeleted
	p.step()
	p.role("allgone")
	children := p.all("child")
	require.Len(t, children, n)
	for _, c := range children {
		_, ok := followed(t, kt, c)
		require.False(t, ok, "child %d is not a member after its group exits", c)
	}
	require.Equal(t, before+n, mustStats(t, kt).ExitDeleted)
	p.step()
}

func TestLifecycleNonLeaderExec(t *testing.T) {
	requireTrackerCaps(t)
	p := startLifecycle(t, "thread-exec", 0)
	tgid := p.role("main")
	kt, _ := trackRoot(t, tgid)
	v0, ok := followed(t, kt, tgid)
	require.True(t, ok)

	p.step()
	require.Eventually(t, func() bool { v, _ := followed(t, kt, tgid); return v.ExecRev == 1 }, 5*time.Second, 10*time.Millisecond)
	v1, _ := followed(t, kt, tgid)
	require.Equal(t, v0.StartNs, v1.StartNs, "de_thread keeps the leader's start time")
	p.wait()
	require.Eventually(t, func() bool { _, ok := followed(t, kt, tgid); return !ok }, 5*time.Second, 10*time.Millisecond)
}

func TestLifecycleVforkExec(t *testing.T) {
	requireTrackerCaps(t)
	p := startLifecycle(t, "vfork-exec", 0)
	root := p.role("parent")
	kt, _ := trackRoot(t, root)
	p.step()
	child := p.role("child")
	_, ok := followed(t, kt, child)
	require.True(t, ok, "a vfork child is a new thread group")
	// The parent resumes when exec releases the old mm, before the
	// sched_process_exec tracepoint fires, so the bump can trail role("child").
	require.Eventually(t, func() bool { v, _ := followed(t, kt, child); return v.ExecRev == 1 }, 5*time.Second, 10*time.Millisecond)
	p.role("childgone")
	_, ok = followed(t, kt, child)
	require.False(t, ok)
	p.step()
}

func TestLifecycleCloneParent(t *testing.T) {
	requireTrackerCaps(t)
	p := startLifecycle(t, "clone-parent", 0)
	caller := p.role("caller")
	pre := p.role("pre")
	kt, _ := trackRoot(t, caller)

	_, ok := followed(t, kt, pre)
	require.False(t, ok, "documented limit: a pre-attach CLONE_PARENT sibling has real_parent outside the set")

	p.step()
	post := p.role("post")
	v, ok := followed(t, kt, post)
	require.True(t, ok, "creator lineage follows a post-attach CLONE_PARENT child")
	require.Equal(t, uint32(caller), v.CreatorTgid)
	p.step()
}

func TestLifecycleDoubleForkReparent(t *testing.T) {
	requireTrackerCaps(t)
	p := startLifecycle(t, "double-fork", 0)
	root := p.role("root")
	kt, _ := trackRoot(t, root)
	p.step()
	c := p.role("C")
	b := p.role("B")
	p.role("Bgone")
	v, ok := followed(t, kt, c)
	require.True(t, ok, "C stays followed after B exits")
	require.Equal(t, uint32(b), v.CreatorTgid)
	_, ok = followed(t, kt, b)
	require.False(t, ok)
}

func countFollowed(t *testing.T, kt *kernelTree) int {
	t.Helper()
	snap, err := kt.snapshot()
	require.NoError(t, err)
	return len(snap)
}

func TestLifecycleChurnReturnsToBaseline(t *testing.T) {
	requireTrackerCaps(t)
	p := startLifecycle(t, "churn", 5000)
	root := p.role("root")
	kt, _ := trackRoot(t, root)
	base := countFollowed(t, kt)
	p.step()
	p.role("done")
	require.Equal(t, base, countFollowed(t, kt))
	st := mustStats(t, kt)
	require.Zero(t, st.OverflowAttempts)
	require.GreaterOrEqual(t, st.ForkAdded, uint64(5000))
	p.step()
}

func TestLifecycleOverflowIsCountedAndNamed(t *testing.T) {
	requireTrackerCaps(t)
	const n = 1100
	p := startLifecycle(t, "overflow", n)
	root := p.role("root")
	kt, _ := trackRoot(t, root)
	p.step()
	p.role("ready")
	children := append(p.all("child"), p.all("lastchild")...)
	require.Len(t, children, n)

	var excluded []int
	for _, c := range children {
		if _, ok := followed(t, kt, c); !ok {
			excluded = append(excluded, c)
		}
	}
	require.NotEmpty(t, excluded)
	recs := drainOverflow(t, kt)
	per := map[uint32]int{}
	for _, r := range recs {
		require.NotEmpty(t, commString(r.Comm))
		per[r.Tgid]++
	}
	for _, c := range excluded {
		require.Equal(t, 1, per[uint32(c)], "child %d has exactly one overflow record", c)
	}
	require.EqualValues(t, len(excluded), mustStats(t, kt).OverflowAttempts)

	last := p.role("lastchild")
	_, lastFollowed := followed(t, kt, last)
	require.False(t, lastFollowed, "the last child is past capacity")
	g := p.role("grandchild")
	_, ok := followed(t, kt, g)
	require.False(t, ok, "a descendant of an overflowed process is not followed")
	require.Zero(t, per[uint32(g)], "and yields no record")
	p.step()
}

func TestBootstrapOverflowIsNamedOnce(t *testing.T) {
	requireTrackerCaps(t)
	const n = 1100
	p := startLifecycle(t, "overflow", n, "pre")
	root := p.role("root")
	p.role("ready")
	kt, res := trackRoot(t, root)
	children := append(p.all("child"), p.all("lastchild")...)

	excluded := map[uint32]bool{}
	for _, c := range children {
		if _, ok := followed(t, kt, c); !ok {
			excluded[uint32(c)] = true
		}
	}
	require.NotEmpty(t, excluded)
	recs := drainOverflow(t, kt)
	distinct := map[Gen]int{}
	per := map[uint32]int{}
	for _, r := range recs {
		distinct[Gen{TGID: r.Tgid, StartNS: r.StartNs}]++
		per[r.Tgid]++
	}
	for c := range excluded {
		require.GreaterOrEqual(t, per[c], 1, "excluded child %d is named", c)
		require.LessOrEqual(t, per[c], res.Passes)
	}
	// The grandchild's parent is excluded, so it is never an insert attempt.
	require.Len(t, distinct, len(excluded))
	require.EqualValues(t, len(recs), mustStats(t, kt).OverflowAttempts)
	p.step()
}

func TestBootstrapWithExitAndReparentDuringScan(t *testing.T) {
	requireTrackerCaps(t)
	p := startLifecycle(t, "scan-race", 0)
	orphan := p.role("orphan")
	root := p.role("root")
	p.role("churner")
	kt, _ := trackRoot(t, root)
	p.step()
	p.role("quiet")

	snap, err := kt.snapshot()
	require.NoError(t, err)
	tgids := map[uint32]bool{}
	for g := range snap {
		tgid := g.TGID
		require.False(t, gone(int(tgid)), "followed tgid %d is dead", tgid)
		require.EqualValues(t, procStartTicks(t, int(tgid)), g.StartNS*clkTck/1_000_000_000, "tgid %d is the same lifetime", tgid)
		tgids[tgid] = true
	}
	ok := tgids[uint32(root)]
	require.True(t, ok)
	ok = tgids[uint32(orphan)]
	require.False(t, ok, "documented limit: reparented before the scan")
	p.step()
}

func TestLifecycleExecChainBumpsRevision(t *testing.T) {
	requireTrackerCaps(t)
	p := startLifecycle(t, "exec-chain", 0)
	root := p.role("root")
	kt, _ := trackRoot(t, root)
	p.step()
	child := p.role("child")
	require.Eventually(t, func() bool { v, _ := followed(t, kt, child); return v.ExecRev == 2 }, 5*time.Second, 10*time.Millisecond)
	p.role("childgone")
	p.step()
}
