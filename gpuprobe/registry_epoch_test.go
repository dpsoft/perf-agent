package gpuprobe

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/unwind/interp"
)

// epochRegistrar is a fake registrar for follow mode: RegisterFenced publishes
// through the owner fence, and a PID's registration can be held open.
type epochRegistrar struct {
	mu       sync.Mutex
	gates    map[uint32]chan struct{}
	entered  chan uint32
	installs map[uint32][]proctree.Epoch
	unregs   map[uint32]int
	binaries int
}

func newEpochRegistrar() *epochRegistrar {
	return &epochRegistrar{gates: map[uint32]chan struct{}{}, installs: map[uint32][]proctree.Epoch{},
		unregs: map[uint32]int{}, binaries: 2, entered: make(chan uint32, 16)}
}

func (f *epochRegistrar) hold(pid uint32) chan struct{} {
	g := make(chan struct{})
	f.mu.Lock()
	f.gates[pid] = g
	f.mu.Unlock()
	return g
}

func (f *epochRegistrar) Register(pid uint32) (int, error) { return f.binaries, nil }

func (f *epochRegistrar) RegisterFenced(pid uint32, e proctree.Epoch, owners *proctree.Owners) (int, error) {
	f.mu.Lock()
	g := f.gates[pid]
	delete(f.gates, pid)
	f.mu.Unlock()
	if g != nil {
		f.entered <- pid
		<-g
	}
	ran, err := owners.Fenced(pid, e, func() error {
		f.mu.Lock()
		f.installs[pid] = append(f.installs[pid], e)
		f.mu.Unlock()
		return nil
	})
	if err != nil {
		return 0, err
	}
	if !ran {
		return 0, errStaleOwner
	}
	return f.binaries, nil
}

func (f *epochRegistrar) Unregister(pid uint32) error {
	f.mu.Lock()
	f.unregs[pid]++
	f.mu.Unlock()
	return nil
}

func (f *epochRegistrar) unregCount(pid uint32) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unregs[pid]
}

// kernelGen is the fake authoritative current(pid) the owners consult.
type kernelGen struct {
	mu   sync.Mutex
	gens map[uint32]proctree.Gen
}

func (k *kernelGen) set(g proctree.Gen) { k.mu.Lock(); k.gens[g.TGID] = g; k.mu.Unlock() }
func (k *kernelGen) current(pid uint32) (proctree.Gen, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	g, ok := k.gens[pid]
	return g, ok, nil
}

func followRegistry(t *testing.T, capacity int) (*pidRegistry, *epochRegistrar, *kernelGen, *proctree.Owners) {
	t.Helper()
	reg := newEpochRegistrar()
	k := &kernelGen{gens: map[uint32]proctree.Gen{}}
	owners := proctree.NewOwners(k.current)
	r := newPIDRegistry(reg, capacity)
	r.setOwners(owners, nil)
	t.Cleanup(r.close)
	return r, reg, k, owners
}

func entryOf(r *pidRegistry, pid uint32) (proctree.Epoch, pidRegState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byPID[pid]
	if !ok {
		return 0, 0, false
	}
	return e.epoch, e.state, true
}

// transition moves pid to a newer generation the way the follower does:
// Adopt under the owner lock, with the registry's detach.
func transition(t *testing.T, r *pidRegistry, k *kernelGen, owners *proctree.Owners, g proctree.Gen) proctree.Epoch {
	t.Helper()
	k.set(g)
	e, res, err := owners.Adopt(g, func() { r.detachPID(g.TGID) })
	require.NoError(t, err)
	require.Equal(t, proctree.AdoptNew, res)
	return e
}

func TestAStaleRegistrationCannotMarkOrEraseANewerOwner(t *testing.T) {
	r, reg, k, owners := followRegistry(t, 0)
	const pid = 7
	k.set(proctree.Gen{TGID: pid, StartNS: 1})
	slow := reg.hold(pid)
	r.note(pid) // epoch 1, registering slowly on the worker
	<-reg.entered

	e2 := transition(t, r, k, owners, proctree.Gen{TGID: pid, StartNS: 2})
	unregsAfterTransition := reg.unregCount(pid)
	n, err := r.registerNow(pid) // epoch 2 registers at once
	require.NoError(t, err)
	require.Equal(t, 2, n)

	close(slow) // epoch 1 completes now
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.work) == 0
	}, time.Second, 5*time.Millisecond)
	time.Sleep(20 * time.Millisecond)

	e, state, ok := entryOf(r, pid)
	require.True(t, ok, "the newer owner's entry was erased")
	require.Equal(t, e2, e)
	require.Equal(t, pidReady, state, "a stale result changed the newer owner's state")
	require.Equal(t, unregsAfterTransition, reg.unregCount(pid), "epoch 2's tables were unregistered")
	reg.mu.Lock()
	defer reg.mu.Unlock()
	require.Equal(t, []proctree.Epoch{e2}, reg.installs[pid], "epoch 1's build was installed")
}

func TestSyncEnrollRacingATransitionDoesNotMarkTheNewEntry(t *testing.T) {
	r, reg, k, owners := followRegistry(t, 0)
	const pid = 7
	k.set(proctree.Gen{TGID: pid, StartNS: 1})
	slow := reg.hold(pid)
	outcome := make(chan enrollOutcome, 1)
	go func() {
		o, _ := r.enroll(pid) // the rendezvous for epoch 1, held mid-compile
		outcome <- o
	}()
	<-reg.entered
	e2 := transition(t, r, k, owners, proctree.Gen{TGID: pid, StartNS: 2})
	_, err := r.registerNow(pid)
	require.NoError(t, err)

	close(slow)
	require.Equal(t, enrollFailed, <-outcome, "a stale rendezvous must not report its tables installed")
	e, state, ok := entryOf(r, pid)
	require.True(t, ok)
	require.Equal(t, e2, e)
	require.Equal(t, pidReady, state)
}

func TestLRUReleaseOfAnOldEpochSparesTheNewTables(t *testing.T) {
	r, reg, k, owners := followRegistry(t, 2)
	const a, x, b = 7, 8, 9
	for _, pid := range []uint32{a, x, b} {
		k.set(proctree.Gen{TGID: pid, StartNS: 1})
	}
	_, err := r.registerNow(a) // epoch 1 of a, ready
	require.NoError(t, err)
	busy := reg.hold(x)
	r.note(x) // the worker is now busy with x
	<-reg.entered
	r.note(b) // over capacity: a's epoch-1 tables are queued for release

	transition(t, r, k, owners, proctree.Gen{TGID: a, StartNS: 2})
	_, err = r.registerNow(a) // epoch 2 of a holds new tables
	require.NoError(t, err)
	before := reg.unregCount(a)

	close(busy) // the worker reaches the queued release of epoch 1
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, before, reg.unregCount(a), "an old epoch's LRU release unregistered the new owner's tables")
}

func TestNonFollowRegistryIsUnchanged(t *testing.T) {
	fake := newFakeRegistrar()
	r := newPIDRegistry(fake, 0)
	t.Cleanup(r.close)
	n, err := r.registerNow(7)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.True(t, r.ready(7))
}

// A request paused after it took its owner, while a newer owner registers,
// must publish nothing when it resumes.
func TestARequestPausedAfterOwnerForPublishesNothingStale(t *testing.T) {
	r, reg, k, owners := followRegistry(t, 0)
	const pid = 7
	k.set(proctree.Gen{TGID: pid, StartNS: 1})
	paused, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	r.afterOwnerFor = func(uint32) {
		if first.CompareAndSwap(false, true) { // only R1 pauses; later requests pass
			close(paused)
			<-resume
		}
	}
	done := make(chan struct{})
	go func() { r.note(pid); close(done) }() // R1 holds epoch 1
	<-paused
	e2 := transition(t, r, k, owners, proctree.Gen{TGID: pid, StartNS: 2})
	_, err := r.registerNow(pid) // epoch 2 publishes its entry and tables
	require.NoError(t, err)
	unregs := reg.unregCount(pid)
	close(resume)
	<-done
	time.Sleep(30 * time.Millisecond)

	e, state, ok := entryOf(r, pid)
	require.True(t, ok)
	require.Equal(t, e2, e, "a request that held epoch 1 overwrote epoch 2's entry")
	require.Equal(t, pidReady, state)
	require.Equal(t, unregs, reg.unregCount(pid), "epoch 2's tables were released")
}

// A registration whose owner changed after it returned, but before its
// completion was recorded, must not recreate an entry for the old epoch.
func TestACompletionAfterATransitionDoesNotRecreateTheOldEntry(t *testing.T) {
	r, _, k, owners := followRegistry(t, 0)
	const pid = 7
	k.set(proctree.Gen{TGID: pid, StartNS: 1})
	r.beforeComplete = func(uint32) {
		r.beforeComplete = nil
		transition(t, r, k, owners, proctree.Gen{TGID: pid, StartNS: 2})
	}
	_, _ = r.registerNow(pid) // epoch 1 registers, then the owner changes
	if e, _, ok := entryOf(r, pid); ok {
		_, cur, _ := owners.Current(pid)
		require.Equal(t, cur, e, "an entry for the old epoch was recreated")
	}
}

// The kernel's generation changed but no lifecycle callback has run yet: a
// batch must not reuse the old generation's entry; it adopts the new owner,
// which releases the old tables, and registers again.
func TestABatchAfterAGenerationChangeAdoptsTheNewOwner(t *testing.T) {
	r, reg, k, _ := followRegistry(t, 0)
	const pid = 7
	k.set(proctree.Gen{TGID: pid, StartNS: 1})
	_, err := r.registerNow(pid)
	require.NoError(t, err)
	e1, _, _ := entryOf(r, pid)

	k.set(proctree.Gen{TGID: pid, StartNS: 2}) // no transition delivered
	r.note(pid)
	require.Eventually(t, func() bool {
		e, st, ok := entryOf(r, pid)
		return ok && e != e1 && st == pidReady
	}, time.Second, 5*time.Millisecond, "the batch reused the old generation's entry")
	require.Equal(t, 1, reg.unregCount(pid), "the old generation's tables were not released")
}

// A failed ownership query fails closed: no entry, no registration.
func TestABatchWhoseOwnerQueryFailsRegistersNothing(t *testing.T) {
	reg := newEpochRegistrar()
	owners := proctree.NewOwners(func(uint32) (proctree.Gen, bool, error) {
		return proctree.Gen{}, false, errStaleOwner
	})
	r := newPIDRegistry(reg, 0)
	failures := 0
	r.setOwners(owners, func() { failures++ })
	t.Cleanup(r.close)
	require.False(t, r.note(7))
	_, _, ok := entryOf(r, 7)
	require.False(t, ok)
	require.Equal(t, 1, failures)
}

// The registrar's last word: an interpreter enrolment refused as stale, or an
// owner gone by the end, is a stale registration, not a success.
func TestFencedOutcomeReportsAStaleInterpreterEnrolment(t *testing.T) {
	n, err := fencedOutcome(3, interp.EnrollResult{Stale: true}, true)
	require.ErrorIs(t, err, errStaleOwner)
	require.Zero(t, n)
	n, err = fencedOutcome(3, interp.EnrollResult{Recognised: true}, false)
	require.ErrorIs(t, err, errStaleOwner)
	require.Zero(t, n)
	n, err = fencedOutcome(3, interp.EnrollResult{Recognised: true}, true)
	require.NoError(t, err)
	require.Equal(t, 3, n)
}

func followerFor(r *pidRegistry, owners *proctree.Owners, maps func(uint32) bool) *gpuFollower {
	f := newGPUFollower(owners, r, nil)
	f.mapsShim = maps
	return f
}

// Added adopts first, always, and registers only a PID that maps the shim.
func TestGPUFollowerAddedRegistersOnlyShimMappers(t *testing.T) {
	r, reg, k, owners := followRegistry(t, 0)
	g := proctree.Gen{TGID: 7, StartNS: 1}
	k.set(g)
	f := followerFor(r, owners, func(uint32) bool { return false })
	require.NoError(t, f.Added(proctree.Member{Gen: g}))
	_, _, owned := owners.Current(7)
	require.True(t, owned, "Added adopts before deciding anything")
	time.Sleep(20 * time.Millisecond)
	reg.mu.Lock()
	require.Empty(t, reg.installs[7], "a PID that does not map the shim was registered")
	reg.mu.Unlock()

	g8 := proctree.Gen{TGID: 8, StartNS: 1}
	k.set(g8)
	f.mapsShim = func(uint32) bool { return true }
	require.NoError(t, f.Added(proctree.Member{Gen: g8}))
	require.Eventually(t, func() bool { return r.ready(8) }, time.Second, 5*time.Millisecond)
}

// An exec into an image that does not map the shim still releases the old
// image's tables: the refresh's detach runs whatever the new image is.
func TestExecIntoANonShimImageDropsOldTables(t *testing.T) {
	r, reg, k, owners := followRegistry(t, 0)
	g := proctree.Gen{TGID: 7, StartNS: 1}
	k.set(g)
	f := followerFor(r, owners, func(uint32) bool { return true })
	require.NoError(t, f.Added(proctree.Member{Gen: g}))
	require.Eventually(t, func() bool { return r.ready(7) }, time.Second, 5*time.Millisecond)

	f.mapsShim = func(uint32) bool { return false }
	require.NoError(t, f.Exec(proctree.Member{Gen: g, ExecRev: 1}))
	require.Equal(t, 1, reg.unregCount(7), "the old image's tables were not released")
	require.False(t, r.ready(7))
}

func TestGPUFollowerRemovedReleasesAndStaleAddedDoesNothing(t *testing.T) {
	r, reg, k, owners := followRegistry(t, 0)
	g1, g2 := proctree.Gen{TGID: 7, StartNS: 1}, proctree.Gen{TGID: 7, StartNS: 2}
	k.set(g2)
	f := followerFor(r, owners, func(uint32) bool { return true })
	require.NoError(t, f.Added(proctree.Member{Gen: g1}), "a stale Added is not a failure")
	_, _, owned := owners.Current(7)
	require.False(t, owned, "a stale generation was adopted")

	require.NoError(t, f.Added(proctree.Member{Gen: g2}))
	require.Eventually(t, func() bool { return r.ready(7) }, time.Second, 5*time.Millisecond)
	require.NoError(t, f.Removed(g2))
	require.Equal(t, 1, reg.unregCount(7))
	_, _, owned = owners.Current(7)
	require.False(t, owned)
	require.Equal(t, proctree.SignalGPUEager, f.Signal())
}

// fakeGPUInterp stands in for the GPU's interpreter Set.
type fakeGPUInterp struct {
	res   interp.EnrollResult
	retry func(uint32, error)
}

func (f *fakeGPUInterp) Enroll(uint32, func(string, ...any)) bool { return f.res.Recognised }
func (f *fakeGPUInterp) EnrollFenced(uint32, interp.Fence, func(string, ...any)) interp.EnrollResult {
	return f.res
}
func (f *fakeGPUInterp) Detach(uint32, func(string, ...any))       {}
func (f *fakeGPUInterp) LogCounters(bool, func(string, ...any))    {}
func (f *fakeGPUInterp) Close() error                              { return nil }
func (f *fakeGPUInterp) SetRetryFailureHook(fn func(uint32, error)) { f.retry = fn }

// A GPU interpreter failure is reported once on each channel: the first
// attempt's error through the registrar, a retry's through the Set's hook;
// a stale result is not a failure, and none of them fails native CFI.
func TestGPUInterpreterFailuresAreCountedOncePerChannel(t *testing.T) {
	fake := &fakeGPUInterp{res: interp.EnrollResult{Recognised: true, Err: errStaleOwner}}
	r := &ehmapsRegistrar{interp: fake}
	fails := 0
	r.setInterpFailure(func() { fails++ })

	res := r.enrolInterp(7, interp.OpenFence)
	require.Equal(t, 1, fails, "a first-attempt interpreter error was not counted")
	n, err := fencedOutcome(3, res, true)
	require.NoError(t, err, "a language-only failure failed native CFI registration")
	require.Equal(t, 3, n)

	require.NotNil(t, fake.retry, "the Set's retry-failure hook was not wired")
	fake.retry(7, errStaleOwner)
	require.Equal(t, 2, fails, "a retry failure was not counted")

	fake.res = interp.EnrollResult{Recognised: true, Stale: true}
	r.enrolInterp(7, interp.OpenFence)
	require.Equal(t, 2, fails, "a stale enrolment was counted as a failure")
}
