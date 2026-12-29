package perfmcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dpsoft/perf-agent/internal/pmfixture"
	"github.com/dpsoft/perf-agent/metrics"
)

func sumHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// systemWideCounters is what perf-agent -a --pmu writes: two processes and
// the admitted block.
func systemWideCounters(t *testing.T) []byte {
	in := metrics.PMUInput{Raw: [4]uint64{1000, 2500, 30, 12}, Enabled: [4]uint64{1e9, 1e9, 1e9, 1e9}, WindowNs: 1e9}
	in.Estimate, in.Running = in.Raw, in.Enabled
	for i, n := range []string{"cycles", "instructions", "cache_misses", "branch_misses"} {
		in.Avail[i] = metrics.EventAvail{Name: n, Present: true}
	}
	p := metrics.BuildPMU(in)
	snap := metrics.NewMetricsSnapshot(true)
	snap.Processes[pmfixture.PMUPID] = &metrics.ProcessMetrics{PID: pmfixture.PMUPID, PMU: &p}
	snap.Processes[pmfixture.PMUPID+1] = &metrics.ProcessMetrics{PID: pmfixture.PMUPID + 1, PMU: &p}
	snap.Admitted = &p
	var b bytes.Buffer
	if err := (&metrics.PMUJSONExporter{Writer: &b}).Export(t.Context(), snap); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// What perf-agent writes is what the reader takes: the reader and the
// writer cannot drift apart.
func TestDecodeCountersReadsWhatPerfAgentWrites(t *testing.T) {
	for name, raw := range map[string][]byte{
		"process":     pmfixture.PMUBasic(t),
		"unavailable": pmfixture.PMUUnavailable(t),
		"system-wide": systemWideCounters(t),
	} {
		doc, err := decodeCounters(raw, sumHex(raw))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(doc.Processes) == 0 || *doc.Processes[0].PID != pmfixture.PMUPID {
			t.Errorf("%s: processes %+v", name, doc.Processes)
		}
	}
	doc, _ := decodeCounters(pmfixture.PMUBasic(t), sumHex(pmfixture.PMUBasic(t)))
	if r := doc.Processes[0].Ratios["ipc"]; r.Status != "ok" || *r.Value != 2.5 {
		t.Errorf("ipc %+v", r)
	}
}

func TestDecodeCountersRefusesAnotherFile(t *testing.T) {
	raw := pmfixture.PMUBasic(t)
	_, err := decodeCounters(raw, sumHex([]byte("something else")))
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("err = %v", err)
	}
}

// mutate decodes the basic counters, applies f to the first process and
// encodes the result.
func mutate(t *testing.T, f func(doc, proc map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(pmfixture.PMUBasic(t), &doc); err != nil {
		t.Fatal(err)
	}
	f(doc, doc["processes"].([]any)[0].(map[string]any))
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func event(p map[string]any, name string) map[string]any {
	return p["events"].(map[string]any)[name].(map[string]any)
}

func ratio(p map[string]any, name string) map[string]any {
	return p["ratios"].(map[string]any)[name].(map[string]any)
}

// A document that would make an unknown read as a measurement is refused
// whole, naming where.
func TestDecodeCountersRefusesWhatCouldPassForAMeasurement(t *testing.T) {
	for _, tc := range []struct {
		name, where string
		f           func(doc, p map[string]any)
	}{
		{"unknown field", "bogus", func(d, _ map[string]any) { d["bogus"] = 1 }},
		{"unknown scope", "scope", func(d, _ map[string]any) { d["scope"] = "x" }},
		{"no window", "window_ns", func(d, _ map[string]any) { delete(d, "window_ns") }},
		{"measured event with no raw", "events.cycles.raw", func(_, p map[string]any) { delete(event(p, "cycles"), "raw") }},
		{"measured event with no coverage", "events.cycles.coverage", func(_, p map[string]any) { delete(event(p, "cycles"), "coverage") }},
		{"ratio with no value", "ratios.ipc.value", func(_, p map[string]any) { delete(ratio(p, "ipc"), "value") }},
		{"duplicate pid", "pid", func(d, p map[string]any) { d["processes"] = append(d["processes"].([]any), p) }},
		{"ratio over an unavailable operand", "ratios.ipc", func(_, p map[string]any) {
			e := event(p, "cycles")
			e["status"], e["reason"] = "unavailable", "no such device"
			delete(e, "raw")
			delete(e, "estimate")
			delete(e, "coverage")
			p["status"] = "ok"
		}},
		{"ok ratio over an incomplete operand", "ratios.ipc", func(_, p map[string]any) {
			event(p, "cycles")["status"] = "incomplete"
			event(p, "cycles")["reason"] = "estimate leaves out slices where it never ran"
			p["status"] = "incomplete"
		}},
		{"running past enabled", "events.cycles", func(_, p map[string]any) { event(p, "cycles")["running_ns"] = 2e9 }},
		{"coverage over 1", "events.cycles.coverage", func(_, p map[string]any) { event(p, "cycles")["coverage"] = 1.5 }},
		{"unavailable event with a count", "events.cycles.raw", func(_, p map[string]any) {
			e := event(p, "cycles")
			e["status"], e["reason"] = "unavailable", "no such device"
		}},
		{"unavailable event with no reason", "events.branch_misses.reason", func(_, p map[string]any) {
			e := event(p, "branch_misses")
			e["status"] = "unavailable"
			delete(e, "raw")
			delete(e, "estimate")
			delete(e, "coverage")
			delete(p["ratios"].(map[string]any), "branch_misses_per_kinstr")
		}},
		{"unknown event", "events.stalls", func(_, p map[string]any) { p["events"].(map[string]any)["stalls"] = event(p, "cycles") }},
		{"missing event", "events.cycles", func(_, p map[string]any) { delete(p["events"].(map[string]any), "cycles") }},
		{"process status that hides a loss", "status", func(_, p map[string]any) {
			p["loss"].(map[string]any)["gaps"] = 3
		}},
		{"admitted block in a per-process document", "admitted", func(d, p map[string]any) {
			block := map[string]any{}
			for k, v := range p {
				if k != "pid" && k != "comm" {
					block[k] = v
				}
			}
			d["admitted"] = block
		}},
	} {
		raw := mutate(t, tc.f)
		_, err := decodeCounters(raw, sumHex(raw))
		if err == nil || !strings.Contains(err.Error(), tc.where) {
			t.Errorf("%s: err = %v, want one naming %s", tc.name, err, tc.where)
		}
	}
}

// The counters are read once, through the series root, and the document
// is decoded from the bytes that were hashed.
func TestReadCountersReadsOnce(t *testing.T) {
	dir := t.TempDir()
	raw := pmfixture.PMUBasic(t)
	if err := os.WriteFile(filepath.Join(dir, "001-x-pmu.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("001-x-pmu.json", filepath.Join(dir, "002-x-pmu.json")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	doc, err := readCounters(root, fileIdentity{Name: "001-x-pmu.json", SHA256: sumHex(raw)})
	if err != nil {
		t.Fatal(err)
	}
	// Replacing the file afterwards changes nothing already read.
	if err := os.WriteFile(filepath.Join(dir, "001-x-pmu.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if *doc.Processes[0].PID != pmfixture.PMUPID {
		t.Errorf("doc %+v", doc)
	}
	if _, err := readCounters(root, fileIdentity{Name: "001-x-pmu.json", SHA256: sumHex(raw)}); err == nil {
		t.Error("read a file whose digest is not the manifest's")
	}
	if _, err := readCounters(root, fileIdentity{Name: "002-x-pmu.json", SHA256: sumHex(raw)}); err == nil {
		t.Error("followed a symlink")
	}
	big := bytes.Repeat([]byte(" "), int(maxCountersRead)+1)
	if err := os.WriteFile(filepath.Join(dir, "003-x-pmu.json"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readCounters(root, fileIdentity{Name: "003-x-pmu.json", SHA256: sumHex(big)}); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Errorf("oversize: %v", err)
	}
}

// Nothing may follow the document: not a second value, not a stray
// closing delimiter. Trailing whitespace is fine.
func TestDecodeCountersRefusesTrailingBytes(t *testing.T) {
	base := pmfixture.PMUBasic(t)
	for _, tail := range []string{"]", "}", "{}", " ] ", "x"} {
		raw := append(append([]byte{}, base...), tail...)
		if _, err := decodeCounters(raw, sumHex(raw)); err == nil {
			t.Errorf("accepted the document followed by %q", tail)
		}
	}
	raw := append(append([]byte{}, base...), " \n\t"...)
	if _, err := decodeCounters(raw, sumHex(raw)); err != nil {
		t.Errorf("trailing whitespace: %v", err)
	}
}
