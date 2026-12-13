package dwarfagent

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
)

type fakePrepared struct {
	pid      uint32
	released atomic.Int32
}

func (p *fakePrepared) Release() error { p.released.Add(1); return nil }

// fakeCFI stands in for the PID tracker: it records prepares and installs,
// can fail or block a prepare, and can run a hook just before installing.
type fakeCFI struct {
	mu         sync.Mutex
	prepared   []*fakePrepared
	installed  []uint32
	prepareErr error
	block      chan struct{}
	entered    chan struct{}
	supersede  int // the first N installs report ErrSuperseded
}

func (f *fakeCFI) prepareAll(pid uint32) (preparedCFI, error) {
	if f.entered != nil {
		f.entered <- struct{}{}
	}
	if f.block != nil {
		<-f.block
	}
	if f.prepareErr != nil {
		return nil, f.prepareErr
	}
	p := &fakePrepared{pid: pid}
	f.mu.Lock()
	f.prepared = append(f.prepared, p)
	f.mu.Unlock()
	return p, nil
}

func (f *fakeCFI) install(p preparedCFI) error {
	f.mu.Lock()
	if f.supersede > 0 {
		f.supersede--
		f.mu.Unlock()
		return ehmaps.ErrSuperseded
	}
	f.installed = append(f.installed, p.(*fakePrepared).pid)
	f.mu.Unlock()
	return nil
}

type followerHarness struct {
	cur      proctree.Gen
	cmu      sync.Mutex
	owners   *proctree.Owners
	cfi      *fakeCFI
	detached atomic.Int32
	warmed   atomic.Int32
	failures map[proctree.Signal]int
	fmu      sync.Mutex
	f        *sessionFollower
}

func newHarness(t *testing.T, g proctree.Gen) *followerHarness {
	h := &followerHarness{cur: g, cfi: &fakeCFI{}, failures: map[proctree.Signal]int{}}
	h.owners = proctree.NewOwners(func(uint32) (proctree.Gen, bool, error) {
		h.cmu.Lock()
		defer h.cmu.Unlock()
		return h.cur, true, nil
	})
	h.f = newSessionFollower(h.owners, h.cfi,
		func(uint32) { h.warmed.Add(1) },
		func(uint32) { h.detached.Add(1) },
		func(s proctree.Signal) { h.fmu.Lock(); h.failures[s]++; h.fmu.Unlock() })
	t.Cleanup(h.f.stop)
	return h
}

func (h *followerHarness) setCurrent(g proctree.Gen) { h.cmu.Lock(); h.cur = g; h.cmu.Unlock() }

func (h *followerHarness) failuresOf(s proctree.Signal) int {
	h.fmu.Lock()
	defer h.fmu.Unlock()
	return h.failures[s]
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSessionFollowerStaleBuildIsReleased(t *testing.T) {
	g1, g2 := proctree.Gen{TGID: 7, StartNS: 1}, proctree.Gen{TGID: 7, StartNS: 2}
	h := newHarness(t, g1)
	h.cfi.entered, h.cfi.block = make(chan struct{}, 1), make(chan struct{})
	if err := h.f.Added(proctree.Member{Gen: g1}); err != nil {
		t.Fatal(err)
	}
	<-h.cfi.entered // the build for g1 is in flight
	h.setCurrent(g2)
	if _, _, err := h.owners.Adopt(g2, func() {}); err != nil {
		t.Fatal(err)
	}
	close(h.cfi.block)
	waitFor(t, func() bool {
		h.cfi.mu.Lock()
		defer h.cfi.mu.Unlock()
		return len(h.cfi.prepared) == 1 && h.cfi.prepared[0].released.Load() == 1
	})
	h.cfi.mu.Lock()
	installed := len(h.cfi.installed)
	h.cfi.mu.Unlock()
	if installed != 0 || h.warmed.Load() != 0 {
		t.Fatalf("a build captured under g1 was installed (%d) or warmed (%d)", installed, h.warmed.Load())
	}
}

func TestSessionFollowerExecRefreshesFully(t *testing.T) {
	g := proctree.Gen{TGID: 7, StartNS: 1}
	h := newHarness(t, g)
	if err := h.f.Added(proctree.Member{Gen: g}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.warmed.Load() == 1 })
	if err := h.f.Exec(proctree.Member{Gen: g, ExecRev: 1}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.warmed.Load() == 2 })
	if h.detached.Load() != 1 {
		t.Fatalf("an exec refresh ran detach %d times, want 1 (release the old state first)", h.detached.Load())
	}
	h.cfi.mu.Lock()
	defer h.cfi.mu.Unlock()
	if len(h.cfi.installed) != 2 {
		t.Fatalf("installs %d, want 2 (the exec rebuilds everything)", len(h.cfi.installed))
	}
}

func TestSessionFollowerFailuresAreCounted(t *testing.T) {
	g := proctree.Gen{TGID: 7, StartNS: 1}
	h := newHarness(t, g)
	h.cfi.prepareErr = errors.New("no executable mappings")
	if err := h.f.Added(proctree.Member{Gen: g}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.failuresOf(proctree.SignalCFI) == 1 })
}

func TestStaleAddedSkipsSideWork(t *testing.T) {
	g1, g2 := proctree.Gen{TGID: 7, StartNS: 1}, proctree.Gen{TGID: 7, StartNS: 2}
	h := newHarness(t, g2) // the kernel already has the newer lifetime
	if err := h.f.Added(proctree.Member{Gen: g1}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	h.cfi.mu.Lock()
	n := len(h.cfi.prepared)
	h.cfi.mu.Unlock()
	if n != 0 || h.failuresOf(proctree.SignalCFI) != 0 {
		t.Fatalf("a stale Added prepared %d and counted %d failures", n, h.failuresOf(proctree.SignalCFI))
	}
}

func TestSessionCloseJoinsTheCFIWorkerAndReleasesPrepared(t *testing.T) {
	g := proctree.Gen{TGID: 7, StartNS: 1}
	h := newHarness(t, g)
	h.cfi.entered, h.cfi.block = make(chan struct{}, 1), make(chan struct{})
	if err := h.f.Added(proctree.Member{Gen: g}); err != nil {
		t.Fatal(err)
	}
	<-h.cfi.entered
	stopped := make(chan struct{})
	go func() { h.f.stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stop returned while a build was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(h.cfi.block)
	<-stopped
	h.cfi.mu.Lock()
	defer h.cfi.mu.Unlock()
	if len(h.cfi.prepared) != 1 || h.cfi.prepared[0].released.Load() != 1 || len(h.cfi.installed) != 0 {
		t.Fatalf("after stop: prepared %d, released %d, installed %d; want the in-flight build released once and not installed",
			len(h.cfi.prepared), h.cfi.prepared[0].released.Load(), len(h.cfi.installed))
	}
	if err := h.f.Added(proctree.Member{Gen: g}); err != nil {
		t.Fatalf("a callback after stop must be a quiet no-op: %v", err)
	}
}

func TestOwnerFenceAdmitsOnlyOwnedPIDs(t *testing.T) {
	g := proctree.Gen{TGID: 7, StartNS: 1}
	h := newHarness(t, g)
	of := ownerFence{owners: h.owners}
	if of.Admit(7) {
		t.Fatal("a PID with no owner was admitted")
	}
	e, _, err := h.owners.Adopt(g, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if !of.Admit(7) {
		t.Fatal("an owned PID was refused")
	}
	got, ok := of.Epoch(7)
	if !ok || got != uint64(e) {
		t.Fatalf("Epoch = %d %v, want %d", got, ok, e)
	}
	ran, err := of.Fenced(7, uint64(e)+1, func() error { return nil })
	if ran || err != nil {
		t.Fatal("a stale epoch ran")
	}
}

// A full build superseded by a same-epoch mmap commit is released and built
// again from a fresh snapshot, without counting a failure.
func TestSupersededBuildIsRebuilt(t *testing.T) {
	g := proctree.Gen{TGID: 7, StartNS: 1}
	h := newHarness(t, g)
	h.cfi.supersede = 1
	if err := h.f.Added(proctree.Member{Gen: g}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.warmed.Load() == 1 })
	h.cfi.mu.Lock()
	defer h.cfi.mu.Unlock()
	if len(h.cfi.prepared) != 2 || h.cfi.prepared[0].released.Load() != 1 || len(h.cfi.installed) != 1 {
		t.Fatalf("prepared %d (first released %d), installed %d; want a rebuild after the superseded one",
			len(h.cfi.prepared), h.cfi.prepared[0].released.Load(), len(h.cfi.installed))
	}
	if h.failuresOf(proctree.SignalCFI) != 0 {
		t.Fatal("a superseded build counted a failure")
	}
}

// An exit retires a PID without dropping what collect-time symbolization
// needs: Removed runs the retire, not the full detach a new owner runs.
func TestRemovedRetiresWithoutTheFullDetach(t *testing.T) {
	g := proctree.Gen{TGID: 7, StartNS: 100}
	h := newHarness(t, g)
	var retired atomic.Int32
	h.f.retire = func(uint32) { retired.Add(1) }
	if err := h.f.Added(proctree.Member{Gen: g}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.warmed.Load() == 1 })
	if err := h.f.Removed(g); err != nil {
		t.Fatal(err)
	}
	if retired.Load() != 1 || h.detached.Load() != 0 {
		t.Fatalf("retired %d detached %d, want 1 and 0", retired.Load(), h.detached.Load())
	}
}

// A new generation of a retired PID runs the full detach (dropping the kept
// address cache and resolvers) before it builds anything.
func TestNewOwnerOfARetiredPIDRunsTheFullDetach(t *testing.T) {
	g1, g2 := proctree.Gen{TGID: 7, StartNS: 100}, proctree.Gen{TGID: 7, StartNS: 200}
	h := newHarness(t, g1)
	h.f.retire = func(uint32) {}
	if err := h.f.Added(proctree.Member{Gen: g1}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.warmed.Load() == 1 })
	if err := h.f.Removed(g1); err != nil {
		t.Fatal(err)
	}
	h.setCurrent(g2)
	if err := h.f.Added(proctree.Member{Gen: g2}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.warmed.Load() == 2 })
	if h.detached.Load() != 1 {
		t.Fatalf("detached %d times, want 1 before the new owner warmed", h.detached.Load())
	}
}
