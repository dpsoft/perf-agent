package metrics

// EventAvail says whether one hardware event could be opened for the run,
// and why not when it could not.
type EventAvail struct {
	Name    string
	Present bool
	Reason  string
}

// PMUStatus is how far a counter figure can be trusted.
type PMUStatus string

const (
	// PMUOK is a measurement over every slice in the window.
	PMUOK PMUStatus = "ok"
	// PMUIncomplete is a measurement that missed slices: see PMULoss.
	PMUIncomplete PMUStatus = "incomplete"
	// PMUUnavailable is no measurement at all; Reason says why.
	PMUUnavailable PMUStatus = "unavailable"
)

// worse returns the less trustworthy of two statuses.
func worse(a, b PMUStatus) PMUStatus {
	rank := map[PMUStatus]int{PMUOK: 0, PMUIncomplete: 1, PMUUnavailable: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// PMULoss counts what the totals miss. Read errors and gaps are slices
// charged to no one; insert failures are slices of a process that found no
// room in the accumulation map; FreezeIncomplete means the handler may have
// kept counting after the totals were read; LiveRead means they were read
// while counting went on, so one process's figures may come from different
// slices.
type PMULoss struct {
	ReadErrors       uint64
	Gaps             uint64
	GapEnabledNs     uint64
	InsertFailures   uint64
	FreezeIncomplete bool
	LiveRead         bool
}

// Any reports whether anything was lost.
func (l PMULoss) Any() bool {
	return l.ReadErrors > 0 || l.Gaps > 0 || l.InsertFailures > 0 || l.FreezeIncomplete || l.LiveRead
}

// PMUEvent is one event's totals for one process. Raw is what the counter
// counted; Estimate scales each slice's count by the time the counter was
// enabled over the time it ran, so it is the count had it never been
// multiplexed. UnmeasuredNs is enabled time in slices where it never ran.
type PMUEvent struct {
	Status       PMUStatus
	Raw          uint64
	Estimate     uint64
	EnabledNs    uint64
	RunningNs    uint64
	UnmeasuredNs uint64
	Reason       string
}

// Coverage is the share of enabled time the counter was running, in [0, 1].
func (e PMUEvent) Coverage() float64 {
	if e.EnabledNs == 0 {
		return 0
	}
	return float64(e.RunningNs) / float64(e.EnabledNs)
}

// PMURatio is a ratio of two events of the same group, from raw counts:
// both were counted over the same slices, so no scaling applies.
type PMURatio struct {
	Status PMUStatus
	Value  float64
}

// PMUCounters is one process's (or a set of processes') hardware counters.
type PMUCounters struct {
	Status   PMUStatus
	WindowNs uint64
	Loss     PMULoss
	Events   map[string]PMUEvent
	Ratios   map[string]PMURatio
}

// PMUInput is the totals BuildPMU turns into PMUCounters, indexed like the
// events of the group: cycles, instructions, cache misses, branch misses.
type PMUInput struct {
	Avail                                       [4]EventAvail
	Raw, Estimate, Enabled, Running, Unmeasured [4]uint64
	Loss                                        PMULoss
	WindowNs                                    uint64
}

// neverScheduled is the reason for an event that was enabled but never on
// the PMU: too few counters for the group, every time it was enabled.
const neverScheduled = "never scheduled"

// partlyUnmeasured is the reason a measured event is incomplete when it was
// enabled in slices where it never ran: no count from other slices can stand
// for those, so the estimate covers only the slices it ran in.
const partlyUnmeasured = "estimate leaves out slices where it never ran"

// noMeasuredSlice is the reason for an event with no enabled time at all:
// the process never ran in a slice whose counts were measured.
const noMeasuredSlice = "no measured slice"

// BuildPMU states each event as a measurement or as unavailable, never as a
// 0 standing for unknown, and derives the ratios its operands support.
func BuildPMU(in PMUInput) PMUCounters {
	out := PMUCounters{
		WindowNs: in.WindowNs,
		Loss:     in.Loss,
		Events:   make(map[string]PMUEvent, len(in.Avail)),
		Ratios:   map[string]PMURatio{},
	}
	measuredStatus := PMUOK
	if in.Loss.Any() {
		measuredStatus = PMUIncomplete
	}
	out.Status = PMUUnavailable
	for i, a := range in.Avail {
		e := PMUEvent{EnabledNs: in.Enabled[i], RunningNs: in.Running[i], UnmeasuredNs: in.Unmeasured[i]}
		switch {
		case !a.Present:
			e.Status, e.Reason = PMUUnavailable, a.Reason
		case in.Enabled[i] == 0:
			e.Status, e.Reason = PMUUnavailable, noMeasuredSlice
		case in.Running[i] == 0:
			e.Status, e.Reason = PMUUnavailable, neverScheduled
		default:
			e.Status, e.Raw, e.Estimate = measuredStatus, in.Raw[i], in.Estimate[i]
			if in.Unmeasured[i] > 0 {
				e.Status, e.Reason = PMUIncomplete, partlyUnmeasured
			}
			if out.Status == PMUUnavailable {
				out.Status = e.Status
			} else {
				out.Status = worse(out.Status, e.Status)
			}
		}
		out.Events[a.Name] = e
	}

	ratio := func(name, num, den string, scale float64) {
		n, d := out.Events[num], out.Events[den]
		if n.Status == PMUUnavailable || d.Status == PMUUnavailable || d.Raw == 0 {
			return
		}
		out.Ratios[name] = PMURatio{
			Status: worse(n.Status, d.Status),
			Value:  float64(n.Raw) / float64(d.Raw) * scale,
		}
	}
	ratio("ipc", "instructions", "cycles", 1)
	ratio("cache_misses_per_kinstr", "cache_misses", "instructions", 1000)
	ratio("branch_misses_per_kinstr", "branch_misses", "instructions", 1000)
	return out
}
