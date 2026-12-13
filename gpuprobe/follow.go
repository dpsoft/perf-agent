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
