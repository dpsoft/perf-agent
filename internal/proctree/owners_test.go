package proctree

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeKernel is the authoritative current(pid) for owner tests.
type fakeKernel struct {
	mu   sync.Mutex
	gens map[uint32]Gen
	err  error
}

func (k *fakeKernel) set(g Gen)       { k.mu.Lock(); k.gens[g.TGID] = g; k.mu.Unlock() }
func (k *fakeKernel) drop(pid uint32) { k.mu.Lock(); delete(k.gens, pid); k.mu.Unlock() }
func (k *fakeKernel) fail(err error)  { k.mu.Lock(); k.err = err; k.mu.Unlock() }
func newFakeKernel() *fakeKernel      { return &fakeKernel{gens: map[uint32]Gen{}} }
func (k *fakeKernel) current(pid uint32) (Gen, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return Gen{}, false, k.err
	}
	g, ok := k.gens[pid]
	return g, ok, nil
}

var (
	g1 = Gen{TGID: 7, StartNS: 100}
	g2 = Gen{TGID: 7, StartNS: 200}
)

func TestStaleAsyncCompletionInstallsNothing(t *testing.T) {
	k := newFakeKernel()
	k.set(g1)
	o := NewOwners(k.current)
	e1, res, err := o.Adopt(g1, func() {})
	require.NoError(t, err)
	require.Equal(t, AdoptNew, res)

	k.set(g2) // exec'd away: a new lifetime owns the PID
	_, res, err = o.Adopt(g2, func() {})
	require.NoError(t, err)
	require.Equal(t, AdoptNew, res)

	ran := false
	ok, err := o.Fenced(7, e1, func() error { ran = true; return nil })
	require.NoError(t, err)
	require.False(t, ok)
	require.False(t, ran, "a completion captured under e1 installs nothing")
}

func TestRetiredEpochCannotPublish(t *testing.T) {
	k := newFakeKernel()
	k.set(g1)
	o := NewOwners(k.current)
	e, _, _ := o.Adopt(g1, func() {})
	torn := false
	require.True(t, o.Retire(g1, e, func() { torn = true }))
	require.True(t, torn)
	ok, _ := o.Fenced(7, e, func() error { t.Fatal("ran after retire"); return nil })
	require.False(t, ok)
	require.False(t, o.Retire(g1, e, func() { t.Fatal("teardown twice") }))
}

func TestCleanupAcrossExecIsEpochQualified(t *testing.T) {
	k := newFakeKernel()
	k.set(g1)
	o := NewOwners(k.current)
	e1, _, _ := o.Adopt(g1, func() {})
	detached := 0
	e2, ok, err := o.Refresh(g1, func() { detached++ })
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEqual(t, e1, e2)
	require.Equal(t, 1, detached, "an exec refresh always releases the old state")
	require.False(t, o.Retire(g1, e1, func() { t.Fatal("stale cleanup ran") }))
	_, cur, _ := o.Current(7)
	require.Equal(t, e2, cur)
}

func TestAdoptIsIdempotentForTheSameGeneration(t *testing.T) {
	k := newFakeKernel()
	k.set(g1)
	o := NewOwners(k.current)
	e1, _, _ := o.Adopt(g1, func() {})
	e, res, err := o.Adopt(g1, func() { t.Fatal("detach on the same generation") })
	require.NoError(t, err)
	require.Equal(t, AdoptSame, res)
	require.Equal(t, e1, e)
}

func TestNilOwnersRunsEverything(t *testing.T) {
	var o *Owners
	ok, err := o.Fenced(7, 0, func() error { return errors.New("x") })
	require.True(t, ok)
	require.EqualError(t, err, "x")
	e, res, err := o.Adopt(g1, nil)
	require.Equal(t, Epoch(0), e)
	require.Equal(t, AdoptSame, res)
	require.NoError(t, err)
	e, ok, err = o.Refresh(g1, nil)
	require.Equal(t, Epoch(0), e)
	require.True(t, ok)
	require.NoError(t, err)
	e, g, ok, err := o.AcquireCurrent(7, nil)
	require.Equal(t, Epoch(0), e)
	require.Equal(t, Gen{TGID: 7}, g)
	require.True(t, ok)
	require.NoError(t, err)
	torn := false
	require.True(t, o.Retire(g1, 0, func() { torn = true }))
	require.True(t, torn)
	require.Zero(t, o.QueryErrors())
}

func TestStaleGenerationCannotDisplaceANewerOwner(t *testing.T) {
	k := newFakeKernel()
	k.set(g2)
	o := NewOwners(k.current)
	e2, _, _ := o.Adopt(g2, func() {})
	e, res, err := o.Adopt(g1, func() { t.Fatal("detach for a stale generation") })
	require.NoError(t, err)
	require.Equal(t, AdoptStale, res)
	require.Zero(t, e)
	_, cur, _ := o.Current(7)
	require.Equal(t, e2, cur)
}

func TestStaleGenerationRejectedAfterTheNewerOwnerRetired(t *testing.T) {
	k := newFakeKernel()
	k.set(g2)
	o := NewOwners(k.current)
	e2, _, _ := o.Adopt(g2, func() {})
	require.True(t, o.Retire(g2, e2, func() {}))
	k.drop(7)
	_, res, err := o.Adopt(g1, func() {})
	require.NoError(t, err)
	require.Equal(t, AdoptStale, res)
}

func TestAcquireCurrentIsOneLockHold(t *testing.T) {
	k := newFakeKernel()
	k.set(g1)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	o := NewOwners(func(pid uint32) (Gen, bool, error) {
		g, ok, err := k.current(pid) // the kernel's answer at query time
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return g, ok, err
	})
	var wg sync.WaitGroup
	var acqE Epoch
	wg.Go(func() { acqE, _, _, _ = o.AcquireCurrent(7, func() {}) })
	<-entered
	k.set(g2)
	var adoptRes AdoptResult
	wg.Go(func() { _, adoptRes, _ = o.Adopt(g2, func() {}) })
	time.Sleep(50 * time.Millisecond) // the adopt is now waiting on the shard
	close(release)
	wg.Wait()
	// The acquisition read g1 and adopted it under its hold; only then could
	// the adopt run, and it found g1 owning the PID.
	require.Equal(t, AdoptNew, adoptRes)
	g, e, ok := o.Current(7)
	require.True(t, ok)
	require.Equal(t, g2, g)
	require.NotEqual(t, acqE, e)
}

func TestWaiterRevalidatesAfterRetire(t *testing.T) {
	k := newFakeKernel()
	k.set(g1)
	o := NewOwners(k.current)
	e, _, _ := o.Adopt(g1, func() {})
	inTeardown := make(chan struct{})
	finish := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { o.Retire(g1, e, func() { close(inTeardown); <-finish }) })
	<-inTeardown
	var ok bool
	wg.Go(func() { ok, _ = o.Fenced(7, e, func() error { return nil }) })
	time.Sleep(50 * time.Millisecond)
	close(finish)
	wg.Wait()
	require.False(t, ok, "the waiter saw the retirement once it held the lock")
}

// A1: a failed authoritative query adopts, refreshes, detaches and retires
// nothing, keeps the existing owner, and is counted.
func TestQueryErrorTouchesNothing(t *testing.T) {
	k := newFakeKernel()
	k.set(g1)
	o := NewOwners(k.current)
	e1, _, _ := o.Adopt(g1, func() {})
	k.fail(errors.New("iterator failed"))
	never := func() { t.Fatal("detach on a query error") }

	_, _, err := o.Adopt(g2, never)
	require.Error(t, err)
	_, ok, err := o.Refresh(g1, never)
	require.Error(t, err)
	require.False(t, ok)
	_, _, ok, err = o.AcquireCurrent(7, never)
	require.Error(t, err)
	require.False(t, ok)

	g, e, ok := o.Current(7)
	require.True(t, ok)
	require.Equal(t, g1, g)
	require.Equal(t, e1, e)
	require.EqualValues(t, 3, o.QueryErrors())
}

// Epochs never repeat, across retirement and PID reuse.
func TestEpochsAreMonotoneAcrossReuse(t *testing.T) {
	k := newFakeKernel()
	o := NewOwners(k.current)
	var last Epoch
	for i := range uint64(100) {
		g := Gen{TGID: 7, StartNS: 100 + i}
		k.set(g)
		e, res, err := o.Adopt(g, func() {})
		require.NoError(t, err)
		require.Equal(t, AdoptNew, res)
		require.Greater(t, e, last)
		last = e
		require.True(t, o.Retire(g, e, func() {}))
	}
}

// A retired owner's symbol state is kept for collect, but a new generation
// that takes the PID must not inherit it: Adopt and AcquireCurrent run the
// full detach for a retired PID before the new epoch exists. The retired
// owner itself is gone for Current and Fenced.
var g3own = Gen{TGID: 7, StartNS: 300}

func TestNewOwnerAfterRetireRunsTheFullDetach(t *testing.T) {
	k := newFakeKernel()
	k.set(g1)
	o := NewOwners(k.current)
	e1, _, err := o.Adopt(g1, func() { t.Fatal("first adoption detached") })
	require.NoError(t, err)
	require.True(t, o.Retire(g1, e1, func() {}))
	_, _, ok := o.Current(g1.TGID)
	require.False(t, ok, "a retired owner is still current")
	ran, err := o.Fenced(g1.TGID, e1, func() error { return nil })
	require.NoError(t, err)
	require.False(t, ran, "a retired epoch passed its fence")
	require.False(t, o.Retire(g1, e1, func() { t.Fatal("retired twice") }))

	k.set(g2)
	detached := 0
	_, res, err := o.Adopt(g2, func() { detached++ })
	require.NoError(t, err)
	require.Equal(t, AdoptNew, res)
	require.Equal(t, 1, detached, "the new owner inherited the retired owner's state")

	// The same through AcquireCurrent, the GPU's path.
	_, e2, _ := o.Current(g2.TGID)
	require.True(t, o.Retire(g2, e2, func() {}))
	k.set(g3own)
	detached = 0
	_, g, ok, err := o.AcquireCurrent(g3own.TGID, func() { detached++ })
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, g3own, g)
	require.Equal(t, 1, detached)
}
