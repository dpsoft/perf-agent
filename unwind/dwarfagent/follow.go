package dwarfagent

import (
	"errors"
	"sync"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
)

// cfiWorkQueue bounds the CFI builds waiting for the session worker. A full
// queue counts a CFI failure for the PID rather than blocking the tracker.
const cfiWorkQueue = 1024

// preparedCFI is a PID's CFI built off-lock and not yet installed.
type preparedCFI interface {
	Release() error
}

// cfiTarget is the part of *ehmaps.PIDTracker the follower drives.
type cfiTarget interface {
	prepareAll(pid uint32) (preparedCFI, error)
	install(p preparedCFI) error
}

// trackerCFI adapts *ehmaps.PIDTracker to cfiTarget.
type trackerCFI struct{ t *ehmaps.PIDTracker }

func (c trackerCFI) prepareAll(pid uint32) (preparedCFI, error) {
	p, err := c.t.PrepareAll(pid)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (c trackerCFI) install(p preparedCFI) error { return c.t.Install(p.(*ehmaps.Prepared)) }

type cfiJob struct {
	pid uint32
	e   proctree.Epoch
}

// sessionFollower keeps one DWARF session's per-PID state in step with the
// followed set. A new owner (Added, or Exec, which re-reads everything)
// queues a CFI build for its epoch; one worker builds it off-lock and
// installs it, then warms the address cache, only while that epoch still
// owns the PID. Anything refused or failed releases what it built. The
// owner's detach is the session's newPIDDetach.
type sessionFollower struct {
	owners *proctree.Owners
	cfi    cfiTarget
	warm   func(pid uint32)
	detach func(pid uint32)
	// retire is what an exit runs: detach without dropping collect-time
	// symbolization state. Nil means detach.
	retire func(pid uint32)
	count  func(proctree.Signal)

	mu     sync.Mutex // guards closed and sends on work
	closed bool
	work   chan cfiJob
	wg     sync.WaitGroup
}

func newSessionFollower(owners *proctree.Owners, cfi cfiTarget, warm, detach func(pid uint32), count func(proctree.Signal)) *sessionFollower {
	f := &sessionFollower{
		owners: owners, cfi: cfi, warm: warm, detach: detach, count: count,
		work: make(chan cfiJob, cfiWorkQueue),
	}
	f.wg.Go(f.run)
	return f
}

func (f *sessionFollower) detachFn(pid uint32) func() { return func() { f.detach(pid) } }

func (f *sessionFollower) enqueue(pid uint32, e proctree.Epoch) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	select {
	case f.work <- cfiJob{pid: pid, e: e}:
	default:
		f.count(proctree.SignalCFI)
	}
}

func (f *sessionFollower) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// Added adopts the generation and queues its CFI build. A stale generation
// is skipped, and is not a failure.
func (f *sessionFollower) Added(m proctree.Member) error {
	if f.isClosed() {
		return nil
	}
	e, res, err := f.owners.Adopt(m.Gen, f.detachFn(m.TGID))
	if err != nil {
		return err
	}
	if res == proctree.AdoptNew {
		f.enqueue(m.TGID, e)
	}
	return nil
}

// Exec starts a new ownership of the same generation, releasing the old
// state, and queues a full rebuild.
func (f *sessionFollower) Exec(m proctree.Member) error {
	if f.isClosed() {
		return nil
	}
	e, ok, err := f.owners.Refresh(m.Gen, f.detachFn(m.TGID))
	if err != nil || !ok {
		return err
	}
	f.enqueue(m.TGID, e)
	return nil
}

// Removed retires g if it still owns its PID.
func (f *sessionFollower) Removed(g proctree.Gen) error {
	if f.isClosed() {
		return nil
	}
	cur, e, ok := f.owners.Current(g.TGID)
	if ok && cur == g {
		fn := f.detach
		if f.retire != nil {
			fn = f.retire
		}
		f.owners.Retire(g, e, func() { fn(g.TGID) })
	}
	return nil
}

func (f *sessionFollower) Signal() proctree.Signal { return proctree.SignalCFI }

// supersededRetries bounds the rebuilds of one job whose snapshot keeps
// being overtaken by same-epoch mmap commits.
const supersededRetries = 3

func (f *sessionFollower) run() {
	for job := range f.work {
		f.build(job)
	}
}

// build prepares and installs one job. A snapshot overtaken by a same-epoch
// mmap commit (ErrSuperseded) is released and taken again, so the rows that
// commit added are not replaced away; that is not a failure.
func (f *sessionFollower) build(job cfiJob) {
	for attempt := 0; ; attempt++ {
		if f.isClosed() {
			return // dropped at close: nothing was built for it
		}
		p, err := f.cfi.prepareAll(job.pid)
		if err != nil {
			f.count(proctree.SignalCFI)
			return
		}
		if f.isClosed() {
			_ = p.Release()
			return
		}
		installed, err := f.owners.Fenced(job.pid, job.e, func() error {
			if err := f.cfi.install(p); err != nil {
				return err
			}
			f.warm(job.pid)
			return nil
		})
		if !installed || err != nil {
			_ = p.Release() // a no-op if a poisoned install kept it
		}
		if errors.Is(err, ehmaps.ErrSuperseded) && attempt+1 < supersededRetries {
			continue
		}
		if err != nil {
			f.count(proctree.SignalCFI)
		}
		return
	}
}

// stop makes every later callback a no-op, then joins the worker, which
// releases the build in flight and drops what is queued. Call before the
// session's maps are closed.
func (f *sessionFollower) stop() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	close(f.work)
	f.mu.Unlock()
	f.wg.Wait()
}

// ownerFence is the session's ehmaps.OwnerFence: the mmap path admits and
// publishes only for PIDs this session owns, under their current epoch.
type ownerFence struct{ owners *proctree.Owners }

func (o ownerFence) Admit(pid uint32) bool {
	_, _, ok := o.owners.Current(pid)
	return ok
}

func (o ownerFence) Epoch(pid uint32) (uint64, bool) {
	_, e, ok := o.owners.Current(pid)
	return uint64(e), ok
}

func (o ownerFence) Fenced(pid uint32, epoch uint64, fn func() error) (bool, error) {
	return o.owners.Fenced(pid, proctree.Epoch(epoch), fn)
}

var _ ehmaps.OwnerFence = ownerFence{}
