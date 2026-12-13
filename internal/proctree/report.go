package proctree

import (
	"fmt"
	"strings"
)

// Report is the end-of-run account of what following children did and
// where it fell short. Every limit the tracker can hit has a line.
type Report struct {
	FollowedTotal, FollowedPeak int

	OverflowProcesses uint64 // distinct generations, deduplicated from EV_OVERFLOW
	OverflowAttempts  uint64 // kernel insert attempts that hit the cap
	Overflow          []OverflowEntry
	OverflowSaturated bool

	BootstrapPasses     int
	BootstrapConverged  bool
	BootstrapScanErrors uint64
	ReconcileErrors     uint64
	ConfirmErrors       uint64

	RingbufLost            uint64
	RepairAdded            uint64
	RepairRemoved          uint64
	ExecRepaired           uint64
	PIDReused              uint64
	StaleIgnored           uint64
	TombstoneEvictedEarly  uint64
	TombstoneDroppedFrozen uint64
	TombstonePeak          int

	Failures       map[Signal]uint64
	GPUNotFollowed uint64
}

var reportSignals = []Signal{SignalCFI, SignalInterp, SignalGPUEager, SignalLabels}

// Lines renders the report, one fact per line.
func (r Report) Lines() []string {
	lines := []string{fmt.Sprintf("followed processes: %d total, %d peak", r.FollowedTotal, r.FollowedPeak)}

	var ov strings.Builder
	if r.OverflowSaturated {
		fmt.Fprintf(&ov, "overflow: ≥ %d processes (lower bound: dedup capacity reached)", r.OverflowProcesses)
	} else {
		fmt.Fprintf(&ov, "overflow: %d processes", r.OverflowProcesses)
	}
	fmt.Fprintf(&ov, " (%d insert attempts)", r.OverflowAttempts)
	if r.RingbufLost > 0 && !r.OverflowSaturated {
		ov.WriteString(" (lower bound: ringbuf lost records)")
	}
	if len(r.Overflow) > 0 {
		names := make([]string, len(r.Overflow))
		for i, e := range r.Overflow {
			names[i] = fmt.Sprintf("%d %s", e.TGID, e.Comm)
		}
		ov.WriteString(": " + strings.Join(names, ", "))
	}
	lines = append(lines, ov.String())

	if r.BootstrapConverged {
		lines = append(lines, fmt.Sprintf("bootstrap: %d passes, converged", r.BootstrapPasses))
	} else {
		lines = append(lines, fmt.Sprintf("bootstrap: %d passes, NOT converged, %d scan error(s)", r.BootstrapPasses, r.BootstrapScanErrors))
	}
	lines = append(lines,
		fmt.Sprintf("ringbuf lost: %d (transport records, not processes)", r.RingbufLost),
		fmt.Sprintf("reconcile: %d added, %d removed, %d exec repaired, %d snapshot error(s), %d lookup error(s)",
			r.RepairAdded, r.RepairRemoved, r.ExecRepaired, r.ReconcileErrors, r.ConfirmErrors),
		fmt.Sprintf("stale events ignored: %d", r.StaleIgnored),
		fmt.Sprintf("pid_reused: %d (lower bound)", r.PIDReused),
		fmt.Sprintf("tombstones: peak %d, evicted early %d, dropped while frozen %d",
			r.TombstonePeak, r.TombstoneEvictedEarly, r.TombstoneDroppedFrozen),
	)
	parts := make([]string, len(reportSignals))
	for i, s := range reportSignals {
		parts[i] = fmt.Sprintf("%s=%d", s, r.Failures[s])
	}
	lines = append(lines,
		"failures: "+strings.Join(parts, " "),
		fmt.Sprintf("gpu_not_followed: %d", r.GPUNotFollowed),
	)
	return lines
}
