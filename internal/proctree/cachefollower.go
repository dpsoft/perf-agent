package proctree

// AddrCache is the part of procmap.Resolver a CacheFollower drives.
type AddrCache interface {
	Warm(pid uint32) int
	Invalidate(pid uint32)
}

// CacheFollower keeps a profiler's address-space cache in step with the
// followed set, for profilers whose only PID-keyed state is that cache (the
// FP CPU and off-CPU profilers). A new owner warms it inside the owner
// fence, so a stale generation populates nothing; a PID changing hands
// invalidates it. An exit does not: see Removed.
type CacheFollower struct {
	cache  AddrCache
	owners *Owners
}

// NewCacheFollower returns a Subscriber for cache under owners.
func NewCacheFollower(cache AddrCache, owners *Owners) *CacheFollower {
	return &CacheFollower{cache: cache, owners: owners}
}

func (f *CacheFollower) detach(pid uint32) func() { return func() { f.cache.Invalidate(pid) } }

func (f *CacheFollower) warm(pid uint32, e Epoch) error {
	_, err := f.owners.Fenced(pid, e, func() error { f.cache.Warm(pid); return nil })
	return err
}

// Added adopts the generation and warms its cache. A generation the kernel
// no longer has as current is skipped: not a failure.
func (f *CacheFollower) Added(m Member) error {
	e, res, err := f.owners.Adopt(m.Gen, f.detach(m.TGID))
	if err != nil {
		return err
	}
	if res == AdoptStale {
		return nil
	}
	return f.warm(m.TGID, e)
}

// Exec re-reads the mappings of the same generation under a new epoch.
func (f *CacheFollower) Exec(m Member) error {
	e, ok, err := f.owners.Refresh(m.Gen, f.detach(m.TGID))
	if err != nil || !ok {
		return err
	}
	return f.warm(m.TGID, e)
}

// Removed retires g if it still owns its PID. The cache entry stays: the
// profilers symbolize at Collect, after the capture, and an exited process's
// samples need its mappings then. A new owner of the PID warms over it.
func (f *CacheFollower) Removed(g Gen) error {
	cur, e, ok := f.owners.Current(g.TGID)
	if ok && cur == g {
		f.owners.Retire(g, e, func() {})
	}
	return nil
}

func (f *CacheFollower) Signal() Signal { return SignalLabels }
