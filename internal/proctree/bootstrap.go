package proctree

import (
	"errors"
	"fmt"
)

// maxBootstrapPasses bounds the task-iterator passes. The iterator walks in
// PID order, so a parent with a higher PID than its child needs another
// pass; real trees converge in two or three.
const maxBootstrapPasses = 8

// ErrRootNotFound means the --pid process was not alive for the bootstrap,
// or its number now belongs to a later process, which is never adopted.
var ErrRootNotFound = errors.New("process not found")

// BootstrapResult says how the bootstrap ended. Converged is true only when
// a successful pass inserted nothing; running out of passes is reported, not
// passed off as complete.
type BootstrapResult struct {
	Passes     int
	Converged  bool
	ScanErrors uint64
	Root       Gen
}

// passRunner is the part of kernelTree the bootstrap drives.
type passRunner interface {
	runPass() error
	stats() (kernelStats, error)
	rootGen() (Gen, bool, error)
	lookup(tgid uint32) (proctreeFollowedVal, bool, error)
}

// bootstrap runs task-iterator passes until one succeeds with no insert, or
// maxBootstrapPasses have run. A failed pass counts toward the bound and is
// never a fixed point: it inserted nothing, but it also proved nothing.
// The root is checked after the first successful pass, and again at the end
// against the generation that pass seeded.
func bootstrap(k passRunner, root uint32) (BootstrapResult, error) {
	var res BootstrapResult
	var lastErr error
	rootChecked := false
	for res.Passes < maxBootstrapPasses {
		before, err := k.stats()
		if err != nil {
			return res, err
		}
		res.Passes++
		if err := k.runPass(); err != nil {
			res.ScanErrors++
			lastErr = err
			continue
		}
		if !rootChecked {
			g, ok, err := k.rootGen()
			if err != nil {
				return res, err
			}
			if !ok {
				return res, fmt.Errorf("resolve target pid: %d: %w", root, ErrRootNotFound)
			}
			res.Root = g
			rootChecked = true
		}
		after, err := k.stats()
		if err != nil {
			return res, err
		}
		if after.BootInserted == before.BootInserted {
			res.Converged = true
			break
		}
	}
	if !rootChecked {
		// Only failed passes: the process may well be alive, so the
		// iterator's error is the diagnosis, not ErrRootNotFound.
		return res, fmt.Errorf("bootstrap pid %d: all %d passes failed: %w", root, res.Passes, lastErr)
	}
	v, ok, err := k.lookup(root)
	if err != nil {
		return res, err
	}
	if !ok || v.StartNs != res.Root.StartNS {
		return res, fmt.Errorf("resolve target pid: %d exited during bootstrap: %w", root, ErrRootNotFound)
	}
	return res, nil
}
