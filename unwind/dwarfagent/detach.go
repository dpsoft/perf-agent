package dwarfagent

import (
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
	"github.com/dpsoft/perf-agent/unwind/interp"
	"github.com/dpsoft/perf-agent/unwind/procmap"
)

// newPIDDetach is the one detach of a PID's userspace state in follow mode,
// shared by every lifecycle path. It runs synchronously under the owner lock
// of the transition that calls it, in this order:
//  1. the CFI mappings (tracker.Detach);
//  2. the interpreter modules' per-PID rows and this session's resolvers
//     (set.Detach);
//  3. the lazy enrolment bookkeeping (lazy.forget);
//  4. the address-space cache (res.Invalidate).
//
// Because it is synchronous, a py_procs row published under the old epoch is
// gone before the new epoch exists, and the old epoch's resolver install is
// refused by its fence. Any argument may be nil.
// newPIDRetire is what an exit runs instead: the CFI mappings, the
// interpreter walk rows and the lazy bookkeeping go, but the address-space
// cache and the interpreter resolvers stay, because the session symbolizes
// at Collect, after the capture. A new owner of the PID runs newPIDDetach.
func newPIDRetire(tracker *ehmaps.PIDTracker, set *interp.Set, lazy *lazyInterp, logf func(string, ...any)) func(pid uint32) {
	return func(pid uint32) {
		if tracker != nil {
			if err := tracker.Detach(pid); err != nil && logf != nil {
				logf("follow: detach CFI mappings of pid %d: %v", pid, err)
			}
		}
		set.Retire(pid, logf)
		lazy.forget(pid)
	}
}

func newPIDDetach(tracker *ehmaps.PIDTracker, set *interp.Set, lazy *lazyInterp, res *procmap.Resolver, logf func(string, ...any)) func(pid uint32) {
	return func(pid uint32) {
		if tracker != nil {
			if err := tracker.Detach(pid); err != nil && logf != nil {
				logf("follow: detach CFI mappings of pid %d: %v", pid, err)
			}
		}
		set.Detach(pid, logf)
		lazy.forget(pid)
		if res != nil {
			res.Invalidate(pid)
		}
	}
}
