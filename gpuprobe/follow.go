package gpuprobe

import (
	"fmt"

	"github.com/cilium/ebpf"

	"github.com/dpsoft/perf-agent/internal/proctree"
)

// FollowSource is the follow-children tracker as the GPU consumer uses it.
// *proctree.Tracker satisfies it.
type FollowSource interface {
	// Map is the kernel membership map the uprobe program admits batches by.
	Map() *ebpf.Map
	// Current reports pid's current generation and whether it is followed,
	// from the kernel. An error is never "not followed".
	Current(pid uint32) (proctree.Gen, bool, error)
	Subscribe(s proctree.Subscriber)
	CountFailure(s proctree.Signal)
	// Followed lists every followed generation now; quota mode accounts
	// for the running workers from it before serving any grant.
	Followed() ([]proctree.Gen, error)
}

var _ FollowSource = (*proctree.Tracker)(nil)

// admission is who a listener serves: one PID, every PID, or the followed
// set, and the words a refusal uses.
type admission struct {
	accept func(pid uint32) bool
	why    func(pid, uid uint32) string
}

func admissionFor(cfg Config) admission {
	root := uint32(cfg.PID)
	switch {
	case cfg.Follow != nil:
		return admission{
			accept: func(pid uint32) bool {
				_, ok, err := cfg.Follow.Current(pid)
				return err == nil && ok
			},
			why: func(pid, uid uint32) string {
				return fmt.Sprintf("pid %d (uid %d) is not followed from the attached pid %d", pid, uid, root)
			},
		}
	case root != 0:
		return admission{
			accept: func(pid uint32) bool { return pid == root },
			why: func(pid, uid uint32) string {
				return fmt.Sprintf("pid %d (uid %d) is not the attached pid %d", pid, uid, root)
			},
		}
	default:
		return admission{accept: func(uint32) bool { return true }}
	}
}

// uprobePID is the uprobe link's process filter: the attached PID, or 0 for
// every process in follow mode, where the program filters by the followed
// set instead (a uprobe link filters by one PID only).
func uprobePID(cfg Config) uint32 {
	if cfg.Follow != nil {
		return 0
	}
	return uint32(cfg.PID)
}

// gpuFollower keeps the GPU consumer's CFI registry in step with the
// followed set. A new owner is always adopted first, so the previous owner's
// tables are released whatever the new image is; only then, if the PID maps
// the shim, its registration is queued for the registry's worker. The
// owner's detach (detachGPU) is the registry's detachPID, which drops the
// entry and releases the tables and the interpreter modules' rows,
// synchronously under the owner lock.
type gpuFollower struct {
	owners   *proctree.Owners
	registry *pidRegistry
	mapsShim func(pid uint32) bool
	// cfiAllowed, set only in quota mode, says whether a generation may get
	// GPU CFI (a lifetime this collector granted, or an adopted one). It is
	// asked about the member's own generation, and registration is then
	// bound to that generation. Nil means always, which is every run
	// without a quota.
	cfiAllowed func(gen proctree.Gen) bool
}

// register queues m's GPU CFI if it maps the shim and, in quota mode, if its
// own generation is permitted.
func (f *gpuFollower) register(m proctree.Member) {
	if !f.mapsShim(m.TGID) {
		return
	}
	if f.cfiAllowed == nil {
		f.registry.note(m.TGID)
		return
	}
	if f.cfiAllowed(m.Gen) {
		f.registry.noteGen(m.TGID, m.Gen)
	}
}

func newGPUFollower(owners *proctree.Owners, registry *pidRegistry, shims []ShimFile) *gpuFollower {
	return &gpuFollower{owners: owners, registry: registry, mapsShim: func(pid uint32) bool {
		for _, sf := range shims {
			if ok, err := procMapsHaveInode("/proc", pid, sf.Dev, sf.Ino); err == nil && ok {
				return true
			}
		}
		return false
	}}
}

func (f *gpuFollower) detach(pid uint32) func() { return func() { f.registry.detachPID(pid) } }

// Added adopts the generation, then registers it if it maps the shim. A
// generation the kernel no longer has as current is skipped: not a failure.
func (f *gpuFollower) Added(m proctree.Member) error {
	_, res, err := f.owners.Adopt(m.Gen, f.detach(m.TGID))
	if err != nil {
		return err
	}
	if res == proctree.AdoptStale {
		return nil
	}
	f.register(m)
	return nil
}

// Exec refreshes the generation, which releases the old image's tables, then
// registers the new image if it maps the shim.
func (f *gpuFollower) Exec(m proctree.Member) error {
	_, ok, err := f.owners.Refresh(m.Gen, f.detach(m.TGID))
	if err != nil || !ok {
		return err
	}
	f.register(m)
	return nil
}

// Removed retires g if it still owns its PID.
func (f *gpuFollower) Removed(g proctree.Gen) error {
	cur, e, ok := f.owners.Current(g.TGID)
	if ok && cur == g {
		f.owners.Retire(g, e, f.detach(g.TGID))
	}
	return nil
}

func (f *gpuFollower) Signal() proctree.Signal { return proctree.SignalGPUEager }

// followedShims is the shim identities a followed PID may map: the attach
// targets, with the identity of a bare ShimPath resolved.
func followedShims(cfg Config) ([]ShimFile, error) {
	if len(cfg.ShimFiles) > 0 {
		return cfg.ShimFiles, nil
	}
	dev, ino, err := ShimIdentity(cfg.ShimPath)
	if err != nil {
		return nil, fmt.Errorf("shim identity %s: %w", cfg.ShimPath, err)
	}
	return []ShimFile{{Path: cfg.ShimPath, Dev: dev, Ino: ino}}, nil
}
