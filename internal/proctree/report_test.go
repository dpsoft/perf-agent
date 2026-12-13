package proctree

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReportLinesNameEveryLimit(t *testing.T) {
	r := Report{
		FollowedTotal: 12, FollowedPeak: 5,
		OverflowProcesses: 2, OverflowAttempts: 5,
		Overflow:           []OverflowEntry{{TGID: 1234, Comm: "python3"}, {TGID: 1240, Comm: "python3"}},
		BootstrapPasses:    3,
		BootstrapConverged: true,
		RingbufLost:        0,
		PIDReused:          1,
		Failures:           map[Signal]uint64{SignalCFI: 1, SignalInterp: 2},
	}
	lines := r.Lines()
	require.Contains(t, lines, "followed processes: 12 total, 5 peak")
	require.Contains(t, lines, "overflow: 2 processes (5 insert attempts): 1234 python3, 1240 python3")
	require.Contains(t, lines, "bootstrap: 3 passes, converged")
	require.Contains(t, lines, "ringbuf lost: 0 (transport records, not processes)")
	require.Contains(t, lines, "pid_reused: 1 (lower bound)")
	require.Contains(t, lines, "failures: cfi=1 interp=2 gpu_eager=0 labels=0")
	require.Contains(t, lines, "gpu_not_followed: 0")
	require.Contains(t, lines, "unwind tables: 0 poisoned commit(s), 0 leaked lease(s)")

	r.RingbufLost = 4
	r.BootstrapPasses, r.BootstrapConverged, r.BootstrapScanErrors = 8, false, 1
	lines = r.Lines()
	require.Contains(t, lines, "overflow: 2 processes (5 insert attempts) (lower bound: ringbuf lost records): 1234 python3, 1240 python3")
	require.Contains(t, lines, "bootstrap: 8 passes, NOT converged, 1 scan error(s)")
	require.Contains(t, lines, "ringbuf lost: 4 (transport records, not processes)")

	r.RingbufLost = 0
	r.OverflowSaturated, r.OverflowProcesses = true, 4096
	lines = r.Lines()
	require.Contains(t, lines, "overflow: ≥ 4096 processes (lower bound: dedup capacity reached) (5 insert attempts): 1234 python3, 1240 python3")
}
