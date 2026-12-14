package ehmaps

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"
)

// installFixture is a tracker on real maps plus a live child whose main
// binary has CFI.
type installFixture struct {
	store                           *TableStore
	tr                              *PIDTracker
	cfi, cfiLen, pidMaps, pidMapLen *ebpf.Map
	pid                             uint32
	bin                             string
}

func newInstallFixture(t *testing.T) *installFixture {
	t.Helper()
	requireBPFCaps(t)
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("rlimit: %v", err)
	}
	cfi, cfiLen, pidMaps, pidMapLen := newTestMaps(t)
	t.Cleanup(func() { closeAll(cfi, cfiLen, pidMaps, pidMapLen) })
	store := NewTableStore(cfi, cfiLen)
	bin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	bin, _ = filepath.EvalSymlinks(bin)
	child := exec.Command(bin, "30")
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	time.Sleep(100 * time.Millisecond) // let the exec map the binary
	return &installFixture{store: store, tr: NewPIDTracker(store, pidMaps, pidMapLen),
		cfi: cfi, cfiLen: cfiLen, pidMaps: pidMaps, pidMapLen: pidMapLen,
		pid: uint32(child.Process.Pid), bin: bin}
}

func (f *installFixture) prepare(t *testing.T) *Prepared {
	t.Helper()
	p, err := f.tr.PrepareOne(f.pid, f.bin, "")
	if err != nil {
		t.Fatalf("PrepareOne: %v", err)
	}
	return p
}

func (f *installFixture) tableID(t *testing.T) uint64 {
	t.Helper()
	id, err := ReadBuildID(f.bin)
	if err != nil {
		t.Fatalf("build-id: %v", err)
	}
	return TableIDForBuildID(id)
}

func (f *installFixture) tableInstalled(t *testing.T) bool {
	t.Helper()
	var n uint32
	err := f.cfiLen.Lookup(f.tableID(t), &n)
	if errors.Is(err, ebpf.ErrKeyNotExist) {
		return false
	}
	if err != nil {
		t.Fatalf("cfi_lengths: %v", err)
	}
	return n > 0
}

func (f *installFixture) holders(t *testing.T) int {
	t.Helper()
	f.store.rc.mu.Lock()
	defer f.store.rc.mu.Unlock()
	return len(f.store.rc.byID[f.tableID(t)])
}

func (f *installFixture) mappingLength(t *testing.T) (uint32, bool) {
	t.Helper()
	var n uint32
	err := f.pidMapLen.Lookup(f.pid, &n)
	if errors.Is(err, ebpf.ErrKeyNotExist) {
		return 0, false
	}
	if err != nil {
		t.Fatalf("pid_mapping_lengths: %v", err)
	}
	return n, true
}

// Two preparations of one binary for one PID: installing the second
// releases the first's lease, and the table stays because the second holds
// it; Detach then evicts it.
func TestOverlappingPreparationsOfOneBinaryKeepItsCFI(t *testing.T) {
	f := newInstallFixture(t)
	p1, p2 := f.prepare(t), f.prepare(t)
	if got := f.holders(t); got != 2 {
		t.Fatalf("two preparations hold %d leases, want 2", got)
	}
	if err := f.tr.Install(p1); err != nil {
		t.Fatalf("install p1: %v", err)
	}
	if err := f.tr.Install(p2); err != nil {
		t.Fatalf("install p2: %v", err)
	}
	if !f.tableInstalled(t) || f.holders(t) != 1 {
		t.Fatalf("after replacing p1 with p2: installed=%v holders=%d, want true/1", f.tableInstalled(t), f.holders(t))
	}
	if err := p1.Release(); err != nil {
		t.Fatalf("release of an installed preparation must be a no-op: %v", err)
	}
	if err := f.tr.Detach(f.pid); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if f.tableInstalled(t) || f.holders(t) != 0 {
		t.Fatalf("after detach the table must be evicted")
	}
}

func TestASecondPIDSharingTheBinaryKeepsItsCFI(t *testing.T) {
	f := newInstallFixture(t)
	other := exec.Command(f.bin, "30")
	if err := other.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	time.Sleep(100 * time.Millisecond)
	pa := f.prepare(t)
	pb, err := f.tr.PrepareOne(uint32(other.Process.Pid), f.bin, "")
	if err != nil {
		t.Fatalf("prepare b: %v", err)
	}
	if err := f.tr.Install(pa); err != nil {
		t.Fatal(err)
	}
	if err := f.tr.Install(pb); err != nil {
		t.Fatal(err)
	}
	if err := f.tr.Detach(f.pid); err != nil {
		t.Fatal(err)
	}
	if !f.tableInstalled(t) {
		t.Fatalf("the second PID's table was evicted with the first PID's detach")
	}
}

func failLength(t *testing.T) {
	prev := updateLength
	t.Cleanup(func() { updateLength = prev })
	updateLength = func(*ebpf.Map, uint32, uint32) error { return errors.New("length update failed") }
}

func TestFailedInstallKeepsOldStateAndReleasesTheLease(t *testing.T) {
	f := newInstallFixture(t)
	p1 := f.prepare(t)
	if err := f.tr.Install(p1); err != nil {
		t.Fatal(err)
	}
	oldLen, _ := f.mappingLength(t)
	before := f.holders(t)
	p2 := f.prepare(t)
	failLength(t)
	if err := f.tr.Install(p2); err == nil {
		t.Fatal("install with a failing length write must fail")
	}
	if n, ok := f.mappingLength(t); !ok || n != oldLen {
		t.Fatalf("length %d (present %v), want the old %d", n, ok, oldLen)
	}
	if err := p2.Release(); err != nil {
		t.Fatal(err)
	}
	if got := f.holders(t); got != before {
		t.Fatalf("holders after releasing the failed preparation: %d, want %d", got, before)
	}
	if !f.tableInstalled(t) {
		t.Fatal("the live table was evicted")
	}
}

func TestFailedInstallAppendKeepsOldRows(t *testing.T) {
	f := newInstallFixture(t)
	p1 := f.prepare(t)
	if err := f.tr.Install(p1); err != nil {
		t.Fatal(err)
	}
	oldLen, _ := f.mappingLength(t)
	p2 := f.prepare(t)
	failLength(t)
	if err := f.tr.InstallAppend(p2); err == nil {
		t.Fatal("append with a failing length write must fail")
	}
	if n, _ := f.mappingLength(t); n != oldLen {
		t.Fatalf("length %d, want the old %d", n, oldLen)
	}
	f.tr.mu.Lock()
	rows := len(f.tr.perPID[f.pid].mappings)
	f.tr.mu.Unlock()
	if uint32(rows) != oldLen {
		t.Fatalf("tracker state has %d rows, want the old %d", rows, oldLen)
	}
	_ = p2.Release()
}

func TestRollbackFailurePoisonsAndKeepsBothLeases(t *testing.T) {
	f := newInstallFixture(t)
	p1 := f.prepare(t)
	if err := f.tr.Install(p1); err != nil {
		t.Fatal(err)
	}
	p2 := f.prepare(t)
	failLength(t)
	prev := restoreOuter
	t.Cleanup(func() { restoreOuter = prev })
	restoreOuter = func(*ebpf.Map, uint32, *ebpf.Map) error { return errors.New("restore failed") }
	if err := f.tr.Install(p2); !errors.Is(err, ErrPartialCommit) {
		t.Fatalf("err %v, want ErrPartialCommit", err)
	}
	if _, ok := f.mappingLength(t); ok {
		t.Fatal("a poisoned PID keeps its length entry")
	}
	if got := f.holders(t); got != 2 || !f.tableInstalled(t) {
		t.Fatalf("poisoned: holders=%d installed=%v, want both leases kept", got, f.tableInstalled(t))
	}
	if err := p2.Release(); err != nil || f.holders(t) != 2 {
		t.Fatalf("Release of a poisoned preparation must be a no-op (err %v, holders %d)", err, f.holders(t))
	}
	if got := f.tr.Stats().PoisonedCommits; got != 1 {
		t.Fatalf("PoisonedCommits = %d, want 1", got)
	}
	if err := f.tr.Detach(f.pid); err != nil {
		t.Fatal(err)
	}
	if f.holders(t) != 0 || f.tableInstalled(t) {
		t.Fatal("detach must release both leases")
	}
}

// fakeFence is an OwnerFence whose epochs the test controls.
type fakeFence struct {
	mu       sync.Mutex
	admitted map[uint32]bool
	epoch    map[uint32]uint64
	onEpoch  func(pid uint32) // runs after Epoch hands out a value
}

func (f *fakeFence) Admit(pid uint32) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.admitted[pid] }
func (f *fakeFence) Epoch(pid uint32) (uint64, bool) {
	f.mu.Lock()
	e, ok := f.epoch[pid]
	hook := f.onEpoch
	f.mu.Unlock()
	if ok && hook != nil {
		hook(pid)
	}
	return e, ok
}
func (f *fakeFence) Fenced(pid uint32, e uint64, fn func() error) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.epoch[pid] != e {
		return false, nil
	}
	return true, fn()
}

func TestStaleCompletionLeavesLiveTablesUntouched(t *testing.T) {
	f := newInstallFixture(t)
	live := f.prepare(t)
	if err := f.tr.Install(live); err != nil {
		t.Fatal(err)
	}
	liveLen, _ := f.mappingLength(t)
	fence := &fakeFence{admitted: map[uint32]bool{f.pid: true}, epoch: map[uint32]uint64{f.pid: 2}}
	stale := f.prepare(t) // built for epoch 1, which no longer owns the PID
	ok, err := fence.Fenced(f.pid, 1, func() error { return f.tr.InstallAppend(stale) })
	if ok || err != nil {
		t.Fatalf("a stale completion ran: ok=%v err=%v", ok, err)
	}
	_ = stale.Release()
	if n, _ := f.mappingLength(t); n != liveLen || f.holders(t) != 1 || !f.tableInstalled(t) {
		t.Fatalf("live state changed: len=%d holders=%d", n, f.holders(t))
	}
}

// chanSource feeds Run a scripted event stream.
type chanSource struct{ ch chan MmapEventRecord }

func (c chanSource) Events() <-chan MmapEventRecord { return c.ch }

func TestMmapBuildCannotCrossATransition(t *testing.T) {
	f := newInstallFixture(t)
	fence := &fakeFence{admitted: map[uint32]bool{f.pid: true}, epoch: map[uint32]uint64{f.pid: 1}}
	fence.onEpoch = func(pid uint32) { // the owner changes while the build runs
		fence.mu.Lock()
		fence.epoch[pid]++
		fence.mu.Unlock()
	}
	f.tr.SetExternalLifecycle(fence)
	src := chanSource{ch: make(chan MmapEventRecord, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { f.tr.Run(ctx, src); close(done) }()
	src.ch <- MmapEventRecord{Kind: MmapEvent, PID: f.pid, TID: f.pid, Prot: 0x4, Filename: f.bin}
	time.Sleep(500 * time.Millisecond)
	cancel()
	<-done
	if _, ok := f.mappingLength(t); ok {
		t.Fatal("a build captured under the old owner was installed")
	}
	if f.holders(t) != 0 {
		t.Fatalf("the refused build's lease was not released: holders=%d", f.holders(t))
	}
}

func TestExternalLifecycleDropsUnadmittedAndIgnoresForkExit(t *testing.T) {
	tr := NewPIDTracker(nil, nil, nil)
	fence := &fakeFence{admitted: map[uint32]bool{10: true}, epoch: map[uint32]uint64{}}
	tr.SetExternalLifecycle(fence)
	newExec := 0
	tr.SetOnNewExec(func(uint32) { newExec++ })
	var seen []MmapEventRecord
	src := chanSource{ch: make(chan MmapEventRecord, 8)}
	src.ch <- MmapEventRecord{Kind: ForkEvent, PID: 20, TID: 20}
	src.ch <- MmapEventRecord{Kind: ForkEvent, PID: 10, TID: 10}
	src.ch <- MmapEventRecord{Kind: ExitEvent, PID: 10, TID: 10}
	close(src.ch)
	tr.Run(t.Context(), src, func(ev MmapEventRecord) { seen = append(seen, ev) })
	if len(seen) != 2 {
		t.Fatalf("observers saw %d events, want the 2 of the admitted PID", len(seen))
	}
	for _, ev := range seen {
		if ev.PID != 10 {
			t.Fatalf("an unadmitted PID reached an observer: %+v", ev)
		}
	}
	if newExec != 0 {
		t.Fatal("fork handling ran under the external lifecycle")
	}
}

// A poisoned commit removes the PID's rows, so its binaries are no longer
// installed: a later mmap of one of them must build again, not hit the
// already-seen shortcut.
func TestPoisonedCommitForgetsSeenBinaries(t *testing.T) {
	f := newInstallFixture(t)
	fence := &fakeFence{admitted: map[uint32]bool{f.pid: true}, epoch: map[uint32]uint64{f.pid: 1}}
	f.tr.SetExternalLifecycle(fence)
	if err := f.tr.Install(f.prepare(t)); err != nil {
		t.Fatal(err)
	}
	prevLen, prevRestore := updateLength, restoreOuter
	updateLength = func(*ebpf.Map, uint32, uint32) error { return errors.New("length update failed") }
	restoreOuter = func(*ebpf.Map, uint32, *ebpf.Map) error { return errors.New("restore failed") }
	if err := f.tr.Install(f.prepare(t)); !errors.Is(err, ErrPartialCommit) {
		t.Fatalf("err %v, want ErrPartialCommit", err)
	}
	updateLength, restoreOuter = prevLen, prevRestore

	f.tr.handleFencedMmap(MmapEventRecord{Kind: MmapEvent, PID: f.pid, TID: f.pid, Prot: 0x4, Filename: f.bin})
	if n, ok := f.mappingLength(t); !ok || n == 0 {
		t.Fatal("the binary was skipped as already seen although the poisoned commit removed its rows")
	}
}

// A full snapshot taken before a same-epoch append must not replace it: the
// install is refused as superseded and the appended rows and lease stay.
func TestFullInstallSupersededByANewerAppendKeepsIt(t *testing.T) {
	f := newInstallFixture(t)
	if err := f.tr.Install(f.prepare(t)); err != nil {
		t.Fatal(err)
	}
	full, err := f.tr.PrepareAll(f.pid) // the snapshot, taken first
	if err != nil {
		t.Fatalf("PrepareAll: %v", err)
	}
	appended := f.prepare(t) // a library mapped after the snapshot
	if err := f.tr.InstallAppend(appended); err != nil {
		t.Fatalf("append: %v", err)
	}
	lenAfterAppend, _ := f.mappingLength(t)
	holdersAfterAppend := f.holders(t)

	if err := f.tr.Install(full); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("the stale full install returned %v, want ErrSuperseded", err)
	}
	if n, _ := f.mappingLength(t); n != lenAfterAppend {
		t.Fatalf("the append's rows were replaced: length %d, want %d", n, lenAfterAppend)
	}
	if err := full.Release(); err != nil {
		t.Fatal(err)
	}
	if got := f.holders(t); got != holdersAfterAppend-1 {
		t.Fatalf("holders %d after releasing the superseded build, want %d (the append's lease kept)", got, holdersAfterAppend-1)
	}

	fresh, err := f.tr.PrepareAll(f.pid) // a rebuild after the append is current
	if err != nil {
		t.Fatal(err)
	}
	if err := f.tr.Install(fresh); err != nil {
		t.Fatalf("a current full install was refused: %v", err)
	}
}
