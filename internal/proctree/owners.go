package proctree

import (
	"sync"
	"sync/atomic"
)

// Epoch identifies one ownership of a PID. Epochs come from one counter per
// Owners that never resets, so an epoch is never reused, even after the PID
// is retired and recycled.
type Epoch uint64

// AdoptResult says what Adopt did.
type AdoptResult uint8

const (
	AdoptSame  AdoptResult = iota // g already owns the PID
	AdoptNew                      // g now owns the PID under a new epoch
	AdoptStale                    // the kernel does not have g as the PID's current generation
)

const ownerShards = 64

type owner struct {
	gen   Gen
	epoch Epoch
	// retired: the generation exited and its teardown ran, but some state
	// it left (symbols kept for collect) is still there. It owns nothing:
	// Current and Fenced ignore it. The next owner of the PID detaches it.
	retired bool
}

type ownerShard struct {
	mu sync.Mutex
	m  map[uint32]owner
}

// Owners serializes ownership of every PID-keyed userspace table. Each PID is
// owned by one generation at a time, under an epoch; asynchronous work
// captures the epoch and publishes only while it is still current.
//
// current is the authoritative kernel query (Tracker.Current). Every
// decision that depends on it reads it under the PID's shard lock. A query
// error changes nothing: no adoption, refresh, detach or retirement, and the
// existing owner stays. Errors are counted.
//
// Locks are 64 shards indexed by pid % 64, so a lock outlives any entry.
// Lock order is owner shard lock, then any subsystem lock.
//
// A nil *Owners is non-follow mode: everything runs.
type Owners struct {
	current     func(pid uint32) (Gen, bool, error)
	next        atomic.Uint64
	queryErrors atomic.Uint64
	shards      [ownerShards]ownerShard
}

func NewOwners(current func(pid uint32) (Gen, bool, error)) *Owners {
	o := &Owners{current: current}
	for i := range o.shards {
		o.shards[i].m = make(map[uint32]owner)
	}
	return o
}

func (o *Owners) shard(pid uint32) *ownerShard { return &o.shards[pid%ownerShards] }

func (o *Owners) newEpoch() Epoch { return Epoch(o.next.Add(1)) }

// isCurrent reads the kernel under the caller's shard lock.
func (o *Owners) isCurrent(g Gen) (bool, error) {
	cur, ok, err := o.current(g.TGID)
	if err != nil {
		o.queryErrors.Add(1)
		return false, err
	}
	return ok && cur == g, nil
}

// Adopt makes g the owner of its PID. A g that is not the kernel's current
// generation is stale and touches nothing. The same generation keeps its
// epoch. Otherwise g takes a new epoch and, if another owner existed,
// detach releases that owner's state first.
func (o *Owners) Adopt(g Gen, detach func()) (Epoch, AdoptResult, error) {
	if o == nil {
		return 0, AdoptSame, nil
	}
	s := o.shard(g.TGID)
	s.mu.Lock()
	defer s.mu.Unlock()
	ok, err := o.isCurrent(g)
	if err != nil {
		return 0, AdoptStale, err
	}
	if !ok {
		return 0, AdoptStale, nil
	}
	own, had := s.m[g.TGID]
	if had && own.gen == g && !own.retired {
		return own.epoch, AdoptSame, nil
	}
	e := o.newEpoch()
	if had {
		detach()
	}
	s.m[g.TGID] = owner{gen: g, epoch: e}
	return e, AdoptNew, nil
}

// AcquireCurrent reads the kernel and adopts what it reports, under one hold
// of the PID's lock, so no transition can fall between the read and the
// adoption. It reports false when the PID is not followed.
func (o *Owners) AcquireCurrent(pid uint32, detach func()) (Epoch, Gen, bool, error) {
	if o == nil {
		return 0, Gen{TGID: pid}, true, nil
	}
	s := o.shard(pid)
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok, err := o.current(pid)
	if err != nil {
		o.queryErrors.Add(1)
		return 0, Gen{}, false, err
	}
	if !ok {
		return 0, Gen{}, false, nil
	}
	own, had := s.m[pid]
	if had && own.gen == g && !own.retired {
		return own.epoch, g, true, nil
	}
	e := o.newEpoch()
	if had {
		detach()
	}
	s.m[pid] = owner{gen: g, epoch: e}
	return e, g, true, nil
}

// Refresh starts a new ownership of the same generation, as an exec does:
// it validates g against the kernel, always takes a new epoch and runs
// detach. False means g is stale, and nothing was touched.
func (o *Owners) Refresh(g Gen, detach func()) (Epoch, bool, error) {
	if o == nil {
		return 0, true, nil
	}
	s := o.shard(g.TGID)
	s.mu.Lock()
	defer s.mu.Unlock()
	ok, err := o.isCurrent(g)
	if err != nil || !ok {
		return 0, false, err
	}
	e := o.newEpoch()
	detach()
	s.m[g.TGID] = owner{gen: g, epoch: e}
	return e, true, nil
}

// Fenced runs fn under the PID's lock if e is still its current epoch. A
// waiter re-validates after it acquires the lock.
func (o *Owners) Fenced(pid uint32, e Epoch, fn func() error) (bool, error) {
	if o == nil {
		return true, fn()
	}
	s := o.shard(pid)
	s.mu.Lock()
	defer s.mu.Unlock()
	own, ok := s.m[pid]
	if !ok || own.retired || own.epoch != e {
		return false, nil
	}
	return true, fn()
}

// Retire ends g's ownership under epoch e and runs teardown, only if that
// pair still owns the PID.
func (o *Owners) Retire(g Gen, e Epoch, teardown func()) bool {
	if o == nil {
		teardown()
		return true
	}
	s := o.shard(g.TGID)
	s.mu.Lock()
	defer s.mu.Unlock()
	own, ok := s.m[g.TGID]
	if !ok || own.retired || own.gen != g || own.epoch != e {
		return false
	}
	teardown()
	// Kept as retired, not deleted: whatever teardown left for collect is
	// detached by the PID's next owner, before that owner builds anything.
	own.retired = true
	s.m[g.TGID] = own
	return true
}

// Current reports the PID's owner, if any.
func (o *Owners) Current(pid uint32) (Gen, Epoch, bool) {
	if o == nil {
		return Gen{TGID: pid}, 0, true
	}
	s := o.shard(pid)
	s.mu.Lock()
	defer s.mu.Unlock()
	own, ok := s.m[pid]
	if !ok || own.retired {
		return Gen{}, 0, false
	}
	return own.gen, own.epoch, true
}

// QueryErrors counts failed authoritative queries.
func (o *Owners) QueryErrors() uint64 {
	if o == nil {
		return 0
	}
	return o.queryErrors.Load()
}
