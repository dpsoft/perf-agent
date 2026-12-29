package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
)

// PMUJSONExporter writes the hardware counters as one JSON document: per
// process, each event as a measurement with its coverage or as unavailable
// with a reason, the ratios its operands support, and what was lost.
type PMUJSONExporter struct {
	Writer io.Writer
}

// Name returns the exporter name.
func (e *PMUJSONExporter) Name() string { return "pmu-json" }

// pmuExcludes states what the counts leave out: counts are charged when a
// task switches out, so a slice still running when counting stops is
// charged to no one, and a task that never switches out in the window
// counts nothing.
const pmuExcludes = "slices still running when counting stopped; counts are charged when a task switches out"

type pmuJSONDoc struct {
	Scope     string           `json:"scope"`
	WindowNs  uint64           `json:"window_ns"`
	Excludes  string           `json:"excludes"`
	Processes []pmuJSONProcess `json:"processes"`
	Admitted  *pmuJSONCounters `json:"admitted,omitempty"`
}

type pmuJSONProcess struct {
	PID  uint32 `json:"pid"`
	Comm string `json:"comm"`
	pmuJSONCounters
}

type pmuJSONCounters struct {
	Status PMUStatus               `json:"status"`
	Loss   pmuJSONLoss             `json:"loss"`
	Events map[string]pmuJSONEvent `json:"events"`
	Ratios map[string]pmuJSONRatio `json:"ratios"`
}

type pmuJSONLoss struct {
	ReadErrors       uint64 `json:"read_errors"`
	Gaps             uint64 `json:"gaps"`
	GapEnabledNs     uint64 `json:"gap_enabled_ns"`
	InsertFailures   uint64 `json:"insert_failures"`
	FreezeIncomplete bool   `json:"freeze_incomplete"`
	LiveRead         bool   `json:"live_read"`
}

// pmuJSONEvent leaves raw, estimate and coverage out when the event is
// unavailable, so no 0 there can be read as a measurement.
type pmuJSONEvent struct {
	Status       PMUStatus `json:"status"`
	Raw          *uint64   `json:"raw,omitempty"`
	Estimate     *uint64   `json:"estimate,omitempty"`
	Coverage     *float64  `json:"coverage,omitempty"`
	EnabledNs    uint64    `json:"enabled_ns"`
	RunningNs    uint64    `json:"running_ns"`
	UnmeasuredNs uint64    `json:"unmeasured_ns"`
	Reason       string    `json:"reason,omitzero"`
}

type pmuJSONRatio struct {
	Status PMUStatus `json:"status"`
	Value  float64   `json:"value"`
}

func toJSONCounters(p *PMUCounters) pmuJSONCounters {
	c := pmuJSONCounters{
		Status: p.Status,
		Loss: pmuJSONLoss{
			ReadErrors:       p.Loss.ReadErrors,
			Gaps:             p.Loss.Gaps,
			GapEnabledNs:     p.Loss.GapEnabledNs,
			InsertFailures:   p.Loss.InsertFailures,
			FreezeIncomplete: p.Loss.FreezeIncomplete,
			LiveRead:         p.Loss.LiveRead,
		},
		Events: make(map[string]pmuJSONEvent, len(p.Events)),
		Ratios: make(map[string]pmuJSONRatio, len(p.Ratios)),
	}
	for name, e := range p.Events {
		j := pmuJSONEvent{
			Status:       e.Status,
			EnabledNs:    e.EnabledNs,
			RunningNs:    e.RunningNs,
			UnmeasuredNs: e.UnmeasuredNs,
			Reason:       e.Reason,
		}
		if e.Status != PMUUnavailable {
			j.Raw, j.Estimate, j.Coverage = new(e.Raw), new(e.Estimate), new(e.Coverage())
		}
		c.Events[name] = j
	}
	for name, r := range p.Ratios {
		c.Ratios[name] = pmuJSONRatio(r)
	}
	return c
}

// processComm is pid's command name, or "" once the process is gone.
func processComm(pid uint32) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Export writes the snapshot's counters. Processes are in PID order, with
// the followed root first in follow mode.
func (e *PMUJSONExporter) Export(_ context.Context, snapshot *MetricsSnapshot) error {
	doc := pmuJSONDoc{Scope: "process", Excludes: pmuExcludes, Processes: []pmuJSONProcess{}}
	if snapshot.SystemWide {
		doc.Scope = "admitted processes"
		if snapshot.Admitted != nil {
			doc.Admitted = new(toJSONCounters(snapshot.Admitted))
			doc.WindowNs = snapshot.Admitted.WindowNs
		}
	}
	pids := slices.Sorted(maps.Keys(snapshot.Processes))
	if i := slices.Index(pids, snapshot.Root); snapshot.Root != 0 && i > 0 {
		pids = append(append([]uint32{snapshot.Root}, pids[:i]...), pids[i+1:]...)
	}
	for _, pid := range pids {
		p := snapshot.Processes[pid].PMU
		if p == nil {
			continue
		}
		doc.WindowNs = max(doc.WindowNs, p.WindowNs)
		doc.Processes = append(doc.Processes, pmuJSONProcess{PID: pid, Comm: processComm(pid), pmuJSONCounters: toJSONCounters(p)})
	}

	enc := json.NewEncoder(e.Writer)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("write PMU JSON: %w", err)
	}
	return nil
}
