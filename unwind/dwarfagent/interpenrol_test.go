package dwarfagent

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
	"github.com/dpsoft/perf-agent/unwind/interp"
)

// fakeEnroller stands in for *interp.Set: it recognises the PIDs in claim,
// records every call, and can hold Enroll open until released.
type fakeEnroller struct {
	mu       sync.Mutex
	claim    map[uint32]bool
	enrolls  []uint32
	detaches []uint32
	// When non-nil, Enroll signals entered and then blocks until release.
	entered chan uint32
	release chan struct{}
	called  chan uint32
	// fail makes EnrollFenced report a real error for that PID.
	fail      map[uint32]bool
	retryHook func(uint32, error)
}

func newFakeEnroller(claim ...uint32) *fakeEnroller {
	f := &fakeEnroller{claim: map[uint32]bool{}, called: make(chan uint32, 64)}
	for _, p := range claim {
		f.claim[p] = true
	}
	return f
}

func (f *fakeEnroller) EnrollFenced(pid uint32, _ interp.Fence, _ func(string, ...any)) interp.EnrollResult {
	if f.entered != nil {
		f.entered <- pid
		<-f.release
	}
	f.mu.Lock()
	f.enrolls = append(f.enrolls, pid)
	ok := f.claim[pid]
	var err error
	if f.fail[pid] {
		err = errors.New("unsupported build")
	}
	f.mu.Unlock()
	f.called <- pid
	return interp.EnrollResult{Recognised: ok || err != nil, Err: err}
}

func (f *fakeEnroller) SetRetryFailureHook(fn func(uint32, error)) {
	f.mu.Lock()
	f.retryHook = fn
	f.mu.Unlock()
}

func (f *fakeEnroller) Detach(pid uint32, _ func(string, ...any)) {
	f.mu.Lock()
	f.detaches = append(f.detaches, pid)
	f.mu.Unlock()
}

func (f *fakeEnroller) counts() (enrolls, detaches []uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uint32(nil), f.enrolls...), append([]uint32(nil), f.detaches...)
}

func waitEnroll(t *testing.T, f *fakeEnroller, want uint32) {
	t.Helper()
	select {
	case got := <-f.called:
		if got != want {
			t.Fatalf("Enroll(%d), want Enroll(%d)", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Enroll(%d) never happened", want)
	}
}

// settle waits for the worker to have taken pid's verdict, so the next event
// is ordered after it rather than racing it.
func settle(t *testing.T, l *lazyInterp, pid uint32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		l.mu.Lock()
		st := l.pids[pid]
		l.mu.Unlock()
		if st == pidClaimed || st == pidForeign {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("pid %d never settled", pid)
}

func noLog(string, ...any) {}

func execMmap(pid uint32) ehmaps.MmapEventRecord {
	return ehmaps.MmapEventRecord{Kind: ehmaps.MmapEvent, PID: pid, TID: pid, Prot: 0x5, Filename: "/usr/bin/python3.14"}
}

func exit(pid uint32) ehmaps.MmapEventRecord {
	return ehmaps.MmapEventRecord{Kind: ehmaps.ExitEvent, PID: pid, TID: pid}
}

func TestLazyInterpEnrolsOncePerProcess(t *testing.T) {
	f := newFakeEnroller(100)
	l := newLazyInterp(f, noLog)
	for range 50 {
		l.sampled(100)
	}
	waitEnroll(t, f, 100)
	settle(t, l, 100)
	for range 50 {
		l.sampled(100)
	}
	l.sampled(0) // the idle task, never a process
	l.close()

	enrolls, _ := f.counts()
	if len(enrolls) != 1 {
		t.Fatalf("enrolls = %v, want exactly one look at pid 100", enrolls)
	}
	if !l.recognisedAny() {
		t.Fatal("recognisedAny false after a module recognised pid 100")
	}
}

// An exec into an interpreter shows up as executable mmaps of the new image.
// A process already judged foreign must be looked at again after one; a
// claimed process must not be.
func TestLazyInterpExecReArmsForeignOnly(t *testing.T) {
	f := newFakeEnroller(200)
	l := newLazyInterp(f, noLog)
	defer l.close()

	l.sampled(100) // foreign: a shell about to exec
	waitEnroll(t, f, 100)
	settle(t, l, 100)
	l.sampled(200) // claimed
	waitEnroll(t, f, 200)
	settle(t, l, 200)

	l.observe(execMmap(100))
	l.observe(execMmap(200))
	// A mapping that is not executable re-arms nothing.
	l.observe(ehmaps.MmapEventRecord{Kind: ehmaps.MmapEvent, PID: 100, TID: 100, Prot: 0x1, Filename: "/data"})

	l.sampled(100)
	waitEnroll(t, f, 100)
	l.sampled(200)
	select {
	case p := <-f.called:
		t.Fatalf("Enroll(%d) again; a claimed process is not re-armed by an mmap", p)
	case <-time.After(100 * time.Millisecond):
	}
}

// PID reuse: a claimed process's module state is detached at exit, and the
// PID is looked at afresh by its next occupant's first sample.
func TestLazyInterpExitDetachesClaimedAndForgets(t *testing.T) {
	f := newFakeEnroller(100)
	l := newLazyInterp(f, noLog)
	defer l.close()

	l.sampled(100)
	waitEnroll(t, f, 100)
	settle(t, l, 100)
	l.sampled(300) // foreign
	waitEnroll(t, f, 300)
	settle(t, l, 300)

	// A thread exit is not a process exit.
	l.observe(ehmaps.MmapEventRecord{Kind: ehmaps.ExitEvent, PID: 100, TID: 101})
	l.observe(exit(100))
	l.observe(exit(300))
	l.observe(exit(999)) // never seen

	if _, d := f.counts(); len(d) != 1 || d[0] != 100 {
		t.Fatalf("detaches = %v, want [100]: only a claimed process has module state", d)
	}
	l.sampled(100)
	waitEnroll(t, f, 100)
}

// The exit that lands while Enroll is running must not detach under it -- the
// record Enroll writes would survive -- but must not be lost either.
func TestLazyInterpExitDuringEnrolDetachesAfter(t *testing.T) {
	f := newFakeEnroller(100)
	f.entered = make(chan uint32)
	f.release = make(chan struct{})
	l := newLazyInterp(f, noLog)

	l.sampled(100)
	<-f.entered
	l.observe(exit(100))
	if _, d := f.counts(); len(d) != 0 {
		t.Fatalf("detached %v while Enroll was still running", d)
	}
	close(f.release)
	waitEnroll(t, f, 100)
	l.close()

	if _, d := f.counts(); len(d) != 1 || d[0] != 100 {
		t.Fatalf("detaches = %v, want [100] once Enroll returned", d)
	}
	l.mu.Lock()
	_, kept := l.pids[100]
	l.mu.Unlock()
	if kept {
		t.Fatal("pid 100 still tracked after it exited; a recycled pid would never be looked at")
	}
}

// A full queue defers a first look rather than losing it: the PID is not
// marked seen, so its next sample offers it again.
func TestLazyInterpFullQueueDefers(t *testing.T) {
	l := &lazyInterp{pids: map[uint32]pidInterpState{}, queue: make(chan uint32, 1)}
	l.sampled(100)
	l.sampled(200)
	if got := l.deferred.Load(); got != 1 {
		t.Fatalf("deferred = %d, want 1", got)
	}
	if _, seen := l.pids[200]; seen {
		t.Fatal("pid 200 marked seen although it never reached the queue")
	}
	<-l.queue
	l.sampled(200)
	if got := <-l.queue; got != 200 {
		t.Fatalf("queued %d, want 200 on its next sample", got)
	}
}

func TestLazyInterpNilIsNoop(t *testing.T) {
	var l *lazyInterp
	l.sampled(1)
	l.observe(exit(1))
	l.close()
	if l.recognisedAny() {
		t.Fatal("nil enroller recognised something")
	}
}

// followFence wires l to a real Owners the way follow mode does.
func followFence(l *lazyInterp, o *proctree.Owners) {
	l.setFence(func(pid uint32) (interp.Fence, proctree.Epoch, bool) {
		_, e, ok := o.Current(pid)
		if !ok {
			return nil, 0, false
		}
		return func(publish func() error) (bool, error) { return o.Fenced(pid, e, publish) }, e, true
	})
	l.setFenced(o.Fenced)
}

// The old owner's worker must not erase a newer owner's state: its
// post-enrolment detach runs under its own epoch, which the transition
// retired.
func TestForgetDuringEnrolDoesNotEraseANewerOwner(t *testing.T) {
	const pid = 7
	g1, g2 := proctree.Gen{TGID: pid, StartNS: 1}, proctree.Gen{TGID: pid, StartNS: 2}
	cur := g1
	var cmu sync.Mutex
	o := proctree.NewOwners(func(uint32) (proctree.Gen, bool, error) {
		cmu.Lock()
		defer cmu.Unlock()
		return cur, true, nil
	})
	if _, _, err := o.Adopt(g1, func() {}); err != nil {
		t.Fatal(err)
	}
	f := newFakeEnroller(pid)
	f.entered, f.release = make(chan uint32, 1), make(chan struct{})
	l := newLazyInterp(f, t.Logf)
	defer l.close()
	followFence(l, o)

	l.sampled(pid)
	<-f.entered // the old owner's enrolment is in flight
	cmu.Lock()
	cur = g2
	cmu.Unlock()
	if _, _, err := o.Adopt(g2, func() { l.forget(pid) }); err != nil {
		t.Fatal(err)
	}
	close(f.release)
	waitEnroll(t, f, pid)
	time.Sleep(20 * time.Millisecond) // let the worker finish its post-enrol step

	f.entered = nil
	l.sampled(pid) // the new owner's first sample
	waitEnroll(t, f, pid)
	time.Sleep(20 * time.Millisecond)
	if _, detaches := f.counts(); len(detaches) != 0 {
		t.Fatalf("the old owner's worker detached the PID %d time(s) under the new owner", len(detaches))
	}
}

func TestInterpFailureReachesTheHookOnce(t *testing.T) {
	const pid = 9
	f := newFakeEnroller()
	f.fail = map[uint32]bool{pid: true}
	l := newLazyInterp(f, t.Logf)
	defer l.close()
	var failures atomic.Int32
	l.setFailure(func() { failures.Add(1) })
	l.sampled(pid)
	waitEnroll(t, f, pid)
	time.Sleep(20 * time.Millisecond)
	if n := failures.Load(); n != 1 {
		t.Fatalf("a first-attempt failure reached the hook %d times, want 1", n)
	}
	f.mu.Lock()
	hook := f.retryHook
	f.mu.Unlock()
	if hook == nil {
		t.Fatal("the Set's retry-failure hook was not wired")
	}
	hook(pid, errors.New("retry failed"))
	if n := failures.Load(); n != 2 {
		t.Fatalf("a retry failure reached the hook %d times in total, want 2", n)
	}
}

func TestUnadmittedPIDIsNotOffered(t *testing.T) {
	f := newFakeEnroller(5)
	l := newLazyInterp(f, t.Logf)
	defer l.close()
	l.setAdmit(func(pid uint32) bool { return pid != 5 })
	l.sampled(5)
	time.Sleep(20 * time.Millisecond)
	if enrolls, _ := f.counts(); len(enrolls) != 0 {
		t.Fatal("a PID the owner does not admit was enrolled")
	}
}

func TestForgetIsBookkeepingOnly(t *testing.T) {
	f := newFakeEnroller(5)
	l := newLazyInterp(f, t.Logf)
	defer l.close()
	l.sampled(5)
	waitEnroll(t, f, 5)
	time.Sleep(20 * time.Millisecond)
	l.forget(5)
	if _, detaches := f.counts(); len(detaches) != 0 {
		t.Fatal("forget detached; the detach callback owns that")
	}
	l.mu.Lock()
	_, seen := l.pids[5]
	l.mu.Unlock()
	if seen {
		t.Fatal("forget left the PID recorded")
	}
}

func TestPIDDetachToleratesNilParts(t *testing.T) {
	detach := newPIDDetach(nil, nil, nil, nil, t.Logf)
	detach(5) // must not panic
}

// Two transitions while one enrolment is blocked: the in-flight marker must
// survive both, so the stale worker cannot write a final state over the
// latest owner, whose next sample must really enrol it.
func TestRepeatedTransitionsKeepTheInFlightMarker(t *testing.T) {
	const pid = 7
	gens := []proctree.Gen{{TGID: pid, StartNS: 1}, {TGID: pid, StartNS: 2}, {TGID: pid, StartNS: 3}}
	cur := gens[0]
	var cmu sync.Mutex
	o := proctree.NewOwners(func(uint32) (proctree.Gen, bool, error) {
		cmu.Lock()
		defer cmu.Unlock()
		return cur, true, nil
	})
	if _, _, err := o.Adopt(gens[0], func() {}); err != nil {
		t.Fatal(err)
	}
	f := newFakeEnroller(pid)
	f.entered, f.release = make(chan uint32, 1), make(chan struct{})
	l := newLazyInterp(f, t.Logf)
	defer l.close()
	followFence(l, o)

	l.sampled(pid)
	<-f.entered
	for _, g := range gens[1:] { // two transitions while discovery is blocked
		cmu.Lock()
		cur = g
		cmu.Unlock()
		if _, _, err := o.Adopt(g, func() { l.forget(pid) }); err != nil {
			t.Fatal(err)
		}
	}
	l.sampled(pid) // a sample of the latest owner before the stale worker finishes
	close(f.release)
	waitEnroll(t, f, pid)
	time.Sleep(20 * time.Millisecond)

	f.entered = nil
	l.sampled(pid)
	waitEnroll(t, f, pid) // the latest owner is really enrolled
	if enrolls, _ := f.counts(); len(enrolls) != 2 {
		t.Fatalf("EnrollFenced ran %d times, want 2 (the stale attempt and the latest owner)", len(enrolls))
	}
}

// A sample's admission check takes the owner lock, and an owner transition
// holds that lock while its detach calls forget, which takes the lazy lock.
// The admission must not run under the lazy lock, or the two deadlock.
func TestAdmissionDoesNotDeadlockWithATransitionsForget(t *testing.T) {
	const pid = 7
	g := proctree.Gen{TGID: pid, StartNS: 1}
	o := proctree.NewOwners(func(uint32) (proctree.Gen, bool, error) { return g, true, nil })
	if _, _, err := o.Adopt(g, func() {}); err != nil {
		t.Fatal(err)
	}
	f := newFakeEnroller(pid)
	l := newLazyInterp(f, t.Logf)
	defer l.close()
	inAdmit := make(chan struct{})
	var once sync.Once
	l.setAdmit(func(p uint32) bool {
		once.Do(func() { close(inAdmit) })
		_, _, ok := o.Current(p) // the owner lock
		return ok
	})

	done := make(chan struct{}, 2)
	go func() { // the transition: holds the owner lock, then forgets
		_, _, _ = o.Refresh(g, func() {
			<-inAdmit
			l.forget(pid)
		})
		done <- struct{}{}
	}()
	go func() {
		l.sampled(pid)
		done <- struct{}{}
	}()
	for range 2 {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("a sample's admission and a transition's forget deadlocked")
		}
	}
}
