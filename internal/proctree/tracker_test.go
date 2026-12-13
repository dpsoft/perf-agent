package proctree

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// syncRecorder is a Subscriber safe to read while the tracker goroutine
// delivers to it.
type syncRecorder struct {
	mu  sync.Mutex
	log []string
}

func (r *syncRecorder) add(s string) { r.mu.Lock(); r.log = append(r.log, s); r.mu.Unlock() }
func (r *syncRecorder) Added(m Member) error {
	r.add(fmt.Sprintf("added %d@%d", m.TGID, m.StartNS))
	return nil
}
func (r *syncRecorder) Exec(m Member) error {
	r.add(fmt.Sprintf("exec %d@%d rev=%d", m.TGID, m.StartNS, m.ExecRev))
	return nil
}
func (r *syncRecorder) Removed(g Gen) error {
	r.add(fmt.Sprintf("removed %d@%d", g.TGID, g.StartNS))
	return nil
}
func (r *syncRecorder) Signal() Signal { return SignalCFI }

func (r *syncRecorder) has(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.log {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

func (r *syncRecorder) len() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.log) }

// startSelfTracker follows this test binary, so every child it starts is a
// member from fork.
func startSelfTracker(t *testing.T, cfg Config) (*Tracker, *syncRecorder) {
	t.Helper()
	requireTrackerCaps(t)
	cfg.RootTGID = uint32(os.Getpid())
	tr, err := Start(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	rec := &syncRecorder{}
	tr.Subscribe(rec)
	return tr, rec
}

func TestTrackerAddsWorkersCreatedAfterRun(t *testing.T) {
	tr, rec := startSelfTracker(t, Config{})
	tr.Run()
	cmd := exec.Command("/bin/sleep", "5")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pid := cmd.Process.Pid
	require.Eventually(t, func() bool { return rec.has(fmt.Sprintf("added %d@", pid)) }, 3*time.Second, 10*time.Millisecond)
	g, ok, err := tr.Current(uint32(pid))
	require.NoError(t, err)
	require.True(t, ok)
	in, err := tr.ContainsGen(g)
	require.NoError(t, err)
	require.True(t, in)
}

func TestExecRefreshUpdatesComm(t *testing.T) {
	tr, rec := startSelfTracker(t, Config{})
	tr.Run()
	cmd := exec.Command("/bin/sleep", "5")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pid := uint32(cmd.Process.Pid)
	require.Eventually(t, func() bool { return tr.Comm(pid) == "sleep" }, 3*time.Second, 10*time.Millisecond)
	require.True(t, rec.has(fmt.Sprintf("exec %d@", pid)))
	require.Equal(t, map[string]string{"pid": fmt.Sprint(pid), "comm": "sleep"}, tr.SampleLabels(pid))
}

func TestLostRingRepairedByReconciliation(t *testing.T) {
	drop := func(ev event) bool { return ev.kind != evOverflow }
	tr, rec := startSelfTracker(t, Config{ReconcileEvery: 200 * time.Millisecond, TombstoneTTL: 200 * time.Millisecond, dropEvent: drop})
	tr.Run()

	// The exec comes after the child is Added, so only its revision can
	// tell reconciliation about it.
	cmd := exec.Command("/bin/sh", "-c", "sleep 0.6; exec /bin/sleep 3")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	require.Eventually(t, func() bool { return rec.has(fmt.Sprintf("added %d@", pid)) }, 450*time.Millisecond, 10*time.Millisecond, "Added within two ticks")
	require.Eventually(t, func() bool { return rec.has(fmt.Sprintf("exec %d@", pid)) }, 2*time.Second, 10*time.Millisecond, "the lost exec is repaired by revision")
	require.GreaterOrEqual(t, tr.Report().ExecRepaired, uint64(1))

	brief := exec.Command("/bin/true")
	require.NoError(t, brief.Run()) // begins and ends between ticks
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	require.Eventually(t, func() bool { return rec.has(fmt.Sprintf("removed %d@", pid)) }, 2*time.Second, 10*time.Millisecond, "the exit reaches a tombstone and its teardown")
	require.False(t, rec.has(fmt.Sprintf("added %d@", brief.Process.Pid)), "a lifetime between ticks is never Added")
}

func TestFrozenTrackerHoldsTombstonesUnderTTLAndCapacityPressure(t *testing.T) {
	var held sync.Map
	holding := true
	var holdMu sync.Mutex
	drop := func(ev event) bool {
		holdMu.Lock()
		defer holdMu.Unlock()
		if holding && ev.kind == evExit {
			held.Store(ev.gen, true)
			return true
		}
		return false
	}
	tr, rec := startSelfTracker(t, Config{ReconcileEvery: 100 * time.Millisecond, TombstoneTTL: 200 * time.Millisecond, dropEvent: drop})
	tr.Run()
	spawn := func(n int) {
		for range n {
			c := exec.Command("/bin/true")
			require.NoError(t, c.Run())
		}
	}
	spawn(2500) // exits held back: queued only in the kernel's view
	require.NoError(t, tr.Freeze())
	before := rec.len()
	holdMu.Lock()
	holding = false
	holdMu.Unlock()
	spawn(2500)
	time.Sleep(2 * time.Second)
	require.Equal(t, before, rec.len(), "no callback of any kind after Freeze")
	require.GreaterOrEqual(t, tr.Report().TombstonePeak, 2500)
}

func TestCommandsAreSerialized(t *testing.T) {
	tr, _ := startSelfTracker(t, Config{})
	tr.Run()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			switch i % 3 {
			case 0:
				_ = tr.Freeze()
			case 1:
				_ = tr.Report()
			default:
				_ = tr.Close()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a command did not return")
	}
}

func TestCloseWithoutRun(t *testing.T) {
	tr, _ := startSelfTracker(t, Config{})
	start := time.Now()
	require.NoError(t, tr.Close())
	require.Less(t, time.Since(start), time.Second)
	_, _, err := tr.Current(uint32(os.Getpid()))
	require.Error(t, err, "queries after Close fail rather than reading closed objects")
	r := tr.Report()
	require.Equal(t, 1, r.FollowedPeak, "the cached report covers the root")
}

func TestRepeatedCloseAndReportAfterClose(t *testing.T) {
	tr, _ := startSelfTracker(t, Config{})
	tr.Run()
	require.NoError(t, tr.Close())
	cached := tr.Report()
	require.NoError(t, tr.Close())
	require.NoError(t, tr.Freeze())
	require.Equal(t, cached, tr.Report())
	tr.Run() // a no-op after Close
}

func TestStartRefusesAThreadID(t *testing.T) {
	requireTrackerCaps(t)
	tid := syscall.Gettid()
	if tid == os.Getpid() {
		// The test goroutine runs on the main thread: find another thread.
		entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", os.Getpid()))
		require.NoError(t, err)
		for _, e := range entries {
			if e.Name() != fmt.Sprint(os.Getpid()) {
				_, _ = fmt.Sscan(e.Name(), &tid)
				break
			}
		}
	}
	require.NotEqual(t, os.Getpid(), tid)
	_, err := Start(Config{RootTGID: uint32(tid)})
	require.ErrorContains(t, err, fmt.Sprintf("pid %d is a thread of process %d; pass the process ID", tid, os.Getpid()))
}

func TestManyWorkersRetiredWithinOneTombstoneInterval(t *testing.T) {
	tr, rec := startSelfTracker(t, Config{})
	tr.Run()
	// fork and _exit from a C helper: an exec per worker is too slow to
	// retire 4200 inside one tombstone interval.
	p := startLifecycle(t, "churn", 4200)
	p.role("root")
	start := time.Now()
	p.step()
	p.role("done")
	if d := time.Since(start); d > 5*time.Second {
		t.Skipf("4200 exits took %v, longer than one tombstone interval", d)
	}
	require.Eventually(t, func() bool { return tr.Report().TombstoneEvictedEarly >= 104 }, 3*time.Second, 50*time.Millisecond)
	time.Sleep(6 * time.Second)
	rec.mu.Lock()
	seen := map[string]int{}
	for _, l := range rec.log {
		if strings.HasPrefix(l, "removed ") {
			seen[l]++
		}
	}
	rec.mu.Unlock()
	for l, n := range seen {
		require.Equal(t, 1, n, "%s delivered once", l)
	}
	require.GreaterOrEqual(t, len(seen), 4200)
	p.step()
}

// A producer that keeps the queue full must not keep the loop in one drain:
// a batch is bounded by what was queued when it started.
func TestDrainBatchIsBoundedUnderContinuousRefill(t *testing.T) {
	ch := make(chan event, 64)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case ch <- event{kind: evFork}:
			case <-stop:
				return
			}
		}
	}()
	require.Eventually(t, func() bool { return len(ch) == cap(ch) }, time.Second, time.Millisecond)
	done := make(chan int)
	go func() {
		n := 0
		drainBatch(ch, func(event) { n++ })
		done <- n
	}()
	select {
	case n := <-done:
		require.LessOrEqual(t, n, cap(ch))
	case <-time.After(2 * time.Second):
		t.Fatal("drainBatch never returned under a continuously refilled queue")
	}
}

// blockingSub is a Subscriber whose next callback can be held open.
type blockingSub struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	hold    chan struct{}
}

func (b *blockingSub) note() {
	b.mu.Lock()
	b.calls++
	e, h := b.entered, b.hold
	b.entered, b.hold = nil, nil
	b.mu.Unlock()
	if e != nil {
		close(e)
		<-h
	}
}
func (b *blockingSub) Added(Member) error { b.note(); return nil }
func (b *blockingSub) Exec(Member) error  { b.note(); return nil }
func (b *blockingSub) Removed(Gen) error  { b.note(); return nil }
func (b *blockingSub) Signal() Signal     { return SignalCFI }
func (b *blockingSub) count() int         { b.mu.Lock(); defer b.mu.Unlock(); return b.calls }

// Freeze silences dispatch before anything that can fail and holds even when
// the loop does not answer: with a callback stuck in flight, Freeze still
// returns (with a diagnostic error once its bound passes), after the stuck
// callback finishes, and no callback is delivered after it returns.
func TestFreezeSilencesDispatchEvenWhenTheLoopStalls(t *testing.T) {
	tr, _ := startSelfTracker(t, Config{ReconcileEvery: 50 * time.Millisecond})
	entered, hold := make(chan struct{}), make(chan struct{})
	b := &blockingSub{entered: entered, hold: hold}
	tr.Subscribe(b)
	tr.freezeAck = 200 * time.Millisecond
	tr.Run()
	<-entered // the replayed Added of the root is stuck in the loop

	errc := make(chan error, 1)
	go func() { errc <- tr.Freeze() }()
	time.Sleep(300 * time.Millisecond) // past the acknowledgement bound
	close(hold)                        // the stuck callback finishes
	var err error
	select {
	case err = <-errc:
	case <-time.After(3 * time.Second):
		t.Fatal("Freeze did not return although the loop stalled")
	}
	require.Error(t, err, "the unacknowledged drain is reported")
	after := b.count()
	for range 20 {
		c := exec.Command("/bin/true")
		require.NoError(t, c.Run())
	}
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, after, b.count(), "a callback was delivered after Freeze returned")
}

// A kernel whose task iterator ignores the pidfd filter (before 6.1) breaks
// every ownership query. Start runs that query on the root once and refuses
// with a named error instead of profiling with every owner failing.
func TestSelfQueryRefusesAKernelWhoseQueryFails(t *testing.T) {
	root := Gen{TGID: 7, StartNS: 100}
	require.NoError(t, checkCurrentQuery(func(uint32) (Gen, bool, error) { return root, true, nil }, root))

	err := checkCurrentQuery(func(uint32) (Gen, bool, error) {
		return Gen{}, false, errors.New("record for tgid 1, asked for 7")
	}, root)
	require.ErrorContains(t, err, "follow mode needs Linux 6.1 or newer")
	require.ErrorContains(t, err, "record for tgid 1")

	err = checkCurrentQuery(func(uint32) (Gen, bool, error) { return Gen{}, false, nil }, root)
	require.ErrorContains(t, err, "follow mode needs Linux 6.1 or newer")
	err = checkCurrentQuery(func(uint32) (Gen, bool, error) { return Gen{TGID: 7, StartNS: 99}, true, nil }, root)
	require.ErrorContains(t, err, "follow mode needs Linux 6.1 or newer")
}
