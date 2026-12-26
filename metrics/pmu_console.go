package metrics

import (
	"fmt"
	"io"
)

// WriteHardwareCounters prints p's counters as the console's "Hardware
// Counters" section. Every count is a measurement or says why it is not
// one. aggregate selects the system-wide layout: wider labels, two
// decimals, and a line saying the figures sum the admitted processes.
func WriteHardwareCounters(w io.Writer, p *PMUCounters, aggregate bool) {
	if p.Status == PMUUnavailable {
		_, _ = fmt.Fprintf(w, "\nHardware Counters: not available (%s)\n", p.Events["cycles"].Reason)
		return
	}
	pad, prec := 19, 3
	_, _ = fmt.Fprintf(w, "\nHardware Counters:\n")
	if aggregate {
		pad, prec = 23, 2
		_, _ = fmt.Fprintf(w, "  Scope: admitted processes\n")
	}
	line := func(label, value string) {
		_, _ = fmt.Fprintf(w, "  %-*s %s\n", pad, label+":", value)
	}
	event := func(label, name string) {
		e := p.Events[name]
		if e.Status == PMUUnavailable {
			line(label, "not available ("+e.Reason+")")
			return
		}
		v := fmt.Sprintf("%d", e.Raw)
		if e.RunningNs < e.EnabledNs {
			v += fmt.Sprintf(" (estimate %d, counted %.1f%% of the time", e.Estimate, e.Coverage()*100)
			if e.Reason != "" {
				v += "; incomplete: " + e.Reason
			}
			v += ")"
		}
		line(label, v)
	}
	ratio := func(label, name string) {
		if r, ok := p.Ratios[name]; ok {
			line(label, fmt.Sprintf("%.*f", prec, r.Value))
		}
	}

	event("Total Cycles", "cycles")
	event("Total Instructions", "instructions")
	event("Total Cache Misses", "cache_misses")
	ratio("IPC (Instr/Cycle)", "ipc")
	ratio("Cache Misses/1K Instr", "cache_misses_per_kinstr")
	event("Total Branch Misses", "branch_misses")
	ratio("Branch Misses/1K Instr", "branch_misses_per_kinstr")
	if l := p.Loss; l.Any() {
		s := fmt.Sprintf("%d read errors, %d gaps, %d map insert failures", l.ReadErrors, l.Gaps, l.InsertFailures)
		if l.FreezeIncomplete {
			s += ", counting may not have stopped before the totals were read"
		}
		if l.LiveRead {
			s += ", read while still counting"
		}
		_, _ = fmt.Fprintf(w, "  Incomplete: %s\n", s)
	}
}
