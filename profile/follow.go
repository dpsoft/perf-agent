package profile

import "github.com/dpsoft/perf-agent/internal/proctree"

// addrCache is the part of procmap.Resolver the follower drives.
type addrCache interface {
	Warm(pid uint32) int
	Invalidate(pid uint32)
}

// fpFollower keeps the FP profiler's address-space cache in step with the
// followed set. Its only PID-keyed state is that cache: a new owner warms
// it, inside the owner fence so a stale generation populates nothing, and
// the owner's detach invalidates it.
type fpFollower struct {
	cache  addrCache
	owners *proctree.Owners
}

func newFPFollower(cache addrCache, owners *proctree.Owners) *fpFollower {
	return &fpFollower{cache: cache, owners: owners}
}

func (f *fpFollower) detach(pid uint32) func() { return func() { f.cache.Invalidate(pid) } }

func (f *fpFollower) warm(pid uint32, e proctree.Epoch) error {
	_, err := f.owners.Fenced(pid, e, func() error { f.cache.Warm(pid); return nil })
	return err
}

// Added adopts the generation and warms its cache. A generation the kernel
// no longer has as current is skipped: not a failure.
func (f *fpFollower) Added(m proctree.Member) error {
	e, res, err := f.owners.Adopt(m.Gen, f.detach(m.TGID))
	if err != nil {
		return err
	}
	if res == proctree.AdoptStale {
		return nil
	}
	return f.warm(m.TGID, e)
}

// Exec re-reads the mappings of the same generation under a new epoch.
func (f *fpFollower) Exec(m proctree.Member) error {
	e, ok, err := f.owners.Refresh(m.Gen, f.detach(m.TGID))
	if err != nil || !ok {
		return err
	}
	return f.warm(m.TGID, e)
}

// Removed retires g if it still owns its PID.
func (f *fpFollower) Removed(g proctree.Gen) error {
	cur, e, ok := f.owners.Current(g.TGID)
	if ok && cur == g {
		f.owners.Retire(g, e, f.detach(g.TGID))
	}
	return nil
}

func (f *fpFollower) Signal() proctree.Signal { return proctree.SignalLabels }
