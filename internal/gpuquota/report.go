package gpuquota

import (
	"fmt"
	"time"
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

	// Lifetimes are the granted and adopted lifetimes that are not
	// confirmed healthy or reported an enable failure, ordered by pid, at
	// most 64; LifetimesMore counts the rest.
	Lifetimes     []LifetimeHealth
	LifetimesMore int

	// The grant endpoint's own counts, filled by the collector: requests
	// decided, requests dropped unanswered (not a live followed lifetime,
	// identity failures) or malformed, accepts retried after a temporary
	// failure, death watches that errored, and the last reason.
	GrantRequests, GrantDropped, GrantMalformed, GrantAcceptRetries uint64
	WatchErrors                                                     uint64
	GrantLastErr                                                    string
}

// LifetimeHealth is one worker's line in the report.
type LifetimeHealth struct {
	TGID    uint32
	StartNS uint64
	State   string
	Health  string // confirmed, not_confirmed or unhealthy
	// The producer's cumulative counters; ZeroTime also counts zero-time
	// executions the collector decoded itself.
	EnableFailed, Enabled, Execs, ZeroTime uint64
	// LastValidAge is how long ago the last valid execution was attributed,
	// negative when none was.
	LastValidAge time.Duration
}

// Line is the worker's report line.
func (w LifetimeHealth) Line() string {
	age := "n/a"
	if w.LastValidAge >= 0 {
		age = w.LastValidAge.Round(time.Millisecond).String()
	}
	return fmt.Sprintf("gpu_worker: pid=%d start_ns=%d state=%s health=%s enable_failed=%d enabled=%d "+
		"execs=%d zero_time=%d last_valid_age=%s",
		w.TGID, w.StartNS, w.State, w.Health, w.EnableFailed, w.Enabled, w.Execs, w.ZeroTime, age)
}

// Lines is the aggregate line, then one line per listed worker, then how
// many more were left out.
func (r Report) Lines() []string {
	out := make([]string, 0, 2+len(r.Lifetimes))
	out = append(out, r.Line(), r.GrantLine())
	for _, w := range r.Lifetimes {
		out = append(out, w.Line())
	}
	if r.LifetimesMore > 0 {
		out = append(out, fmt.Sprintf("gpu_worker: +%d more", r.LifetimesMore))
	}
	return out
}

// GrantLine is what the grant endpoint saw, so a run where requests never
// became candidates says why.
func (r Report) GrantLine() string {
	return fmt.Sprintf("gpu_grant: requests=%d dropped=%d malformed=%d accept_retries=%d denied_unbound=%d watch_errors=%d last_error=%q",
		r.GrantRequests, r.GrantDropped, r.GrantMalformed, r.GrantAcceptRetries, r.DeniedUnbound, r.WatchErrors, r.GrantLastErr)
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
