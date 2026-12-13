package proctree

import (
	"errors"
	"fmt"
	"io"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
)

// Gen is one process lifetime: its TGID and the exact start_boottime of its
// thread-group leader in nanoseconds. A recycled PID is a different Gen.
type Gen struct {
	TGID    uint32
	StartNS uint64
}

// kernelStats mirrors proctree_stats, summed over CPUs.
type kernelStats struct {
	ForkAdded, OverflowAttempts, EExistSame, ExecBumped,
	ExitDeleted, BootInserted, BootRecheckDeleted, RingLost uint64
}

// statCount is STAT_MAX in proctree.bpf.c.
const statCount = 8

const rootSeeded = 1

// kernelTree owns the loaded tracker object and its lifecycle links.
type kernelTree struct {
	objs  proctreeObjects
	links []link.Link

	beforeFinalPoll func() // test seam: runs between the lookup and the final pidfd poll
}

// FollowedMapSpec returns a copy of the embedded `followed` map spec, so a
// test or a profiler object can build a compatible map without loading the
// tracker.
func FollowedMapSpec() (*ebpf.MapSpec, error) {
	spec, err := loadProctree()
	if err != nil {
		return nil, fmt.Errorf("load proctree spec: %w", err)
	}
	m, ok := spec.Maps["followed"]
	if !ok {
		return nil, errors.New("proctree spec has no followed map")
	}
	return m.Copy(), nil
}

// loadKernelTree loads the tracker with root as the followed subtree's root.
// Nothing is attached yet, and the root is not seeded until the first pass.
func loadKernelTree(root uint32) (*kernelTree, error) {
	spec, err := loadProctree()
	if err != nil {
		return nil, fmt.Errorf("load proctree spec: %w", err)
	}
	if err := spec.Variables["root_tgid"].Set(root); err != nil {
		return nil, fmt.Errorf("set root_tgid: %w", err)
	}
	kt := &kernelTree{}
	if err := spec.LoadAndAssign(&kt.objs, nil); err != nil {
		return nil, fmt.Errorf("load proctree objects: %w", err)
	}
	return kt, nil
}

// attachLifecycle attaches the fork, exec and exit programs. Until the root
// is seeded they act on nothing, because no creator is followed yet.
func (kt *kernelTree) attachLifecycle() error {
	for _, p := range []*ebpf.Program{kt.objs.HandleFork, kt.objs.HandleExec, kt.objs.HandleExit} {
		l, err := link.AttachTracing(link.TracingOptions{Program: p})
		if err != nil {
			return fmt.Errorf("attach %s: %w", p, err)
		}
		kt.links = append(kt.links, l)
	}
	return nil
}

// runPass runs the task iterator once over every task. A read error fails
// the pass: a partial pass proves nothing about the fixed point.
func (kt *kernelTree) runPass() error {
	it, err := link.AttachIter(link.IterOptions{Program: kt.objs.BootstrapTask})
	if err != nil {
		return fmt.Errorf("attach task iterator: %w", err)
	}
	defer func() { _ = it.Close() }()
	r, err := it.Open()
	if err != nil {
		return fmt.Errorf("open task iterator: %w", err)
	}
	defer func() { _ = r.Close() }()
	if _, err := io.Copy(io.Discard, r); err != nil {
		return fmt.Errorf("read task iterator: %w", err)
	}
	return nil
}

func (kt *kernelTree) stats() (kernelStats, error) {
	var sums [statCount]uint64
	for i := range statCount {
		var per []uint64
		if err := kt.objs.ProctreeStats.Lookup(uint32(i), &per); err != nil {
			return kernelStats{}, fmt.Errorf("read stat %d: %w", i, err)
		}
		for _, v := range per {
			sums[i] += v
		}
	}
	return kernelStats{
		ForkAdded: sums[0], OverflowAttempts: sums[1], EExistSame: sums[2],
		ExecBumped: sums[3], ExitDeleted: sums[4], BootInserted: sums[5],
		BootRecheckDeleted: sums[6], RingLost: sums[7],
	}, nil
}

// rootGen reports the root generation once the first pass seeded it.
func (kt *kernelTree) rootGen() (Gen, bool, error) {
	var v proctreeRootGenVal
	if err := kt.objs.RootGen.Lookup(uint32(0), &v); err != nil {
		return Gen{}, false, fmt.Errorf("read root_gen: %w", err)
	}
	if v.State != rootSeeded {
		return Gen{}, false, nil
	}
	return Gen{TGID: v.Tgid, StartNS: v.StartNs}, true, nil
}

// keyOf is the map key of one generation; pad stays zero.
func keyOf(g Gen) proctreeFollowedKey {
	return proctreeFollowedKey{Tgid: g.TGID, StartNs: g.StartNS}
}

// lookup reports whether the exact generation g is a member. Another
// lifetime of the same TGID is a different key and never answers for g.
func (kt *kernelTree) lookup(g Gen) (proctreeFollowedVal, bool, error) {
	var v proctreeFollowedVal
	err := kt.objs.Followed.Lookup(keyOf(g), &v)
	if errors.Is(err, ebpf.ErrKeyNotExist) {
		return v, false, nil
	}
	if err != nil {
		return v, false, fmt.Errorf("lookup followed %d@%d: %w", g.TGID, g.StartNS, err)
	}
	return v, true, nil
}

// snapshot copies the whole map, every generation kept apart. An iteration
// error makes the snapshot an error: a partial view must never be read as
// "everything absent is gone".
func (kt *kernelTree) snapshot() (map[Gen]proctreeFollowedVal, error) {
	out := make(map[Gen]proctreeFollowedVal)
	var k proctreeFollowedKey
	var v proctreeFollowedVal
	it := kt.objs.Followed.Iterate()
	for it.Next(&k, &v) {
		out[Gen{TGID: k.Tgid, StartNS: k.StartNs}] = v
	}
	if err := it.Err(); err != nil {
		return nil, fmt.Errorf("iterate followed: %w", err)
	}
	return out, nil
}

func (kt *kernelTree) close() error {
	var errs []error
	for _, l := range kt.links {
		errs = append(errs, l.Close())
	}
	kt.links = nil
	errs = append(errs, kt.objs.Close())
	return errors.Join(errs...)
}
