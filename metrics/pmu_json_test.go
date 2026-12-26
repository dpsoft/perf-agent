package metrics

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func exportJSON(t *testing.T, snap *MetricsSnapshot) map[string]any {
	t.Helper()
	var out strings.Builder
	if err := (&PMUJSONExporter{Writer: &out}).Export(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out.String()), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	return doc
}

func TestPMUJSONShape(t *testing.T) {
	in := fullInput()
	in.Avail[3] = EventAvail{Name: "branch_misses", Reason: "operation not supported"}
	in.Raw[2] = 0 // a measured zero stays in the output
	in.Estimate[2] = 0
	in.WindowNs = 5e8
	snap := NewMetricsSnapshot(false)
	snap.Root = 9
	snap.Processes[7] = &ProcessMetrics{PID: 7, PMU: pmuOf(in)}
	snap.Processes[9] = &ProcessMetrics{PID: 9, PMU: pmuOf(in)}

	doc := exportJSON(t, snap)
	if doc["scope"] != "process" || doc["window_ns"] != 5e8 {
		t.Errorf("scope/window: %v %v", doc["scope"], doc["window_ns"])
	}
	if _, ok := doc["admitted"]; ok {
		t.Error("admitted block in a targeted capture")
	}
	if doc["excludes"] != pmuExcludes {
		t.Errorf("excludes = %v, want the unattributed slices stated", doc["excludes"])
	}
	procs := doc["processes"].([]any)
	if len(procs) != 2 || procs[0].(map[string]any)["pid"] != 9.0 {
		t.Fatalf("processes not root first: %v", procs)
	}
	p := procs[1].(map[string]any)
	if p["pid"] != 7.0 || p["status"] != "ok" {
		t.Errorf("process: %v", p)
	}
	events := p["events"].(map[string]any)
	cycles := events["cycles"].(map[string]any)
	if cycles["status"] != "ok" || cycles["raw"] != 1000.0 || cycles["estimate"] != 1000.0 ||
		cycles["enabled_ns"] != 1000.0 || cycles["running_ns"] != 1000.0 || cycles["coverage"] != 1.0 {
		t.Errorf("cycles: %v", cycles)
	}
	if cache := events["cache_misses"].(map[string]any); cache["raw"] != 0.0 {
		t.Errorf("a measured zero was dropped: %v", cache)
	}
	branch := events["branch_misses"].(map[string]any)
	if branch["status"] != "unavailable" || branch["reason"] != "operation not supported" {
		t.Errorf("branch misses: %v", branch)
	}
	if _, ok := branch["raw"]; ok {
		t.Errorf("an unavailable event has a raw count: %v", branch)
	}
	ratios := p["ratios"].(map[string]any)
	if ipc := ratios["ipc"].(map[string]any); ipc["value"] != 2.5 || ipc["status"] != "ok" {
		t.Errorf("ipc: %v", ipc)
	}
	if _, ok := ratios["branch_misses_per_kinstr"]; ok {
		t.Errorf("ratio of an unavailable event: %v", ratios)
	}
	loss := p["loss"].(map[string]any)
	if loss["gaps"] != 0.0 || loss["freeze_incomplete"] != false || loss["live_read"] != false {
		t.Errorf("loss: %v", loss)
	}
}

func TestPMUJSONSystemWideHasTheAdmittedBlock(t *testing.T) {
	snap := NewMetricsSnapshot(true)
	snap.Processes[7] = &ProcessMetrics{PID: 7, PMU: pmuOf(fullInput())}
	snap.Admitted = pmuOf(fullInput())
	doc := exportJSON(t, snap)
	if doc["scope"] != "admitted processes" {
		t.Errorf("scope = %v", doc["scope"])
	}
	adm, ok := doc["admitted"].(map[string]any)
	if !ok || adm["status"] != "ok" {
		t.Errorf("admitted = %v", doc["admitted"])
	}
}
