package gpuquota

import (
	"fmt"
)

// Report is the ledger at one moment.
//
// Target, Live, Charged, UnwatchedCharged, Overshoot, Exhausted, Unhealthy
// and NotConfirmed describe the lifetimes alive now. Every other count is
// cumulative over the run: decisions made and events seen, kept after the
// lifetimes they describe have died.
type Report struct {
	Mode string

	Target    int
	Live      int
	Charged   int
	Overshoot int
	Exhausted bool

	Granted          uint64 // 'G' decided for a new lifetime
	Unknown          uint64 // lifetimes charged at bootstrap
	Adopted          uint64 // unknown lifetimes that proved themselves
	RolledBack       uint64 // grants whose only write failed with zero bytes
	Denied           uint64 // 'D' decided for a new lifetime
	DeniedThrottled  uint64 // refused by admission; never candidates
	DeniedLedgerFull uint64 // refused because the ledger had no room
	DeniedUnbound    uint64 // refused because no watch could be added
	UnknownGranted   uint64
	UnknownDenied    uint64
	ReleasedDead     uint64
	Noncompliant     uint64 // enroll clients this agent did not grant

	UnwatchedCharged int
	Unhealthy        int
	NotConfirmed     int
}

// Line is the report's one-line form, under the follow report.
func (r Report) Line() string {
	return fmt.Sprintf("gpu_workers: mode=%s target=%d live=%d charged=%d granted=%d unknown=%d adopted=%d "+
		"rolled_back=%d denied=%d denied_throttled=%d denied_ledger_full=%d unknown_granted=%d "+
		"unknown_denied=%d released_dead=%d unwatched_charged=%d noncompliant=%d overshoot=%d "+
		"exhausted=%t unhealthy=%d not_confirmed=%d",
		r.Mode, r.Target, r.Live, r.Charged, r.Granted, r.Unknown, r.Adopted,
		r.RolledBack, r.Denied, r.DeniedThrottled, r.DeniedLedgerFull, r.UnknownGranted,
		r.UnknownDenied, r.ReleasedDead, r.UnwatchedCharged, r.Noncompliant, r.Overshoot,
		r.Exhausted, r.Unhealthy, r.NotConfirmed)
}
