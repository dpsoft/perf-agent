//go:build linux

package perfmcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dpsoft/perf-agent/internal/pmfixture"
)

// ipcClaim is one explanation of node with an IPC claim on the counters'
// process.
func ipcClaim(node, value string) []any {
	return []any{map[string]any{
		"node": node,
		"claims": []any{map[string]any{
			"id": "c1", "metric": "ipc", "scope": "process", "process": pmfixture.PMUPID,
			"unit": "instructions/cycle", "value": json.RawMessage(value),
		}},
		"prose": "IPC was {c1}",
	}}
}

// openAt opens path in the profiles root.
func openAt(t *testing.T, c *testClient, path string) opened {
	t.Helper()
	var op openOut
	c.callOK("open", map[string]any{"path": path}, &op)
	return opened{c: c, handle: op.Handle, view: op.DefaultView}
}

// renders numbers each render's output file, which is never replaced.
var renders int

func renderIPC(t *testing.T, o opened, value string) renderOut {
	t.Helper()
	renders++
	text, _ := o.c.call("render_flamegraph", o.args(map[string]any{
		"explanations": ipcClaim(o.nodeID(t, "b"), value), "out": fmt.Sprintf("r%d.html", renders)}))
	var out renderOut
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	return out
}

// A profile captured with counters is checked against them; its bytes are
// the link, so an identical copy is too, and nothing else is, whatever
// capture id it carries.
func TestCounterClaimsOnACapturedProfile(t *testing.T) {
	e, c, r, _ := countersCapture(t, jobOpts{output: true}, "cpu", "pmu")
	o := opened{c: c, handle: string(r.Profiles[0].Open.Handle), view: r.Profiles[0].Open.DefaultView}
	if out := renderIPC(t, o, "2.5"); len(out.Failures) != 0 {
		t.Fatalf("IPC 2.5 failed: %+v", out)
	}
	out := renderIPC(t, o, "2.6")
	if len(out.Failures) != 1 || out.Failures[0].Code != "value_mismatch" || out.Failures[0].Engine.Value != "2.500" {
		t.Errorf("IPC 2.6: %+v", out)
	}

	raw, err := os.ReadFile(filepath.Join(e.profiles, r.Profiles[0].Path))
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, e.profiles, "copy.pb.gz", raw)
	if out := renderIPC(t, openAt(t, c, "copy.pb.gz"), "2.5"); len(out.Failures) != 0 {
		t.Errorf("an identical copy: %+v", out)
	}

	// Other bytes are not the capture's output, even under its id.
	other := pmfixture.Build("cpu", "nanoseconds", []string{"perf-agent.capture_id=" + r.Capture.Capture},
		pmfixture.Sample{Frames: []pmfixture.Frame{pmfixture.Fn("main"), pmfixture.Fn("a"), pmfixture.Fn("b")}, Value: 7})
	writeFixture(t, e.profiles, "other.pb.gz", other)
	out = renderIPC(t, openAt(t, c, "other.pb.gz"), "2.5")
	if len(out.Failures) != 1 || out.Failures[0].Code != "unavailable_fact" {
		t.Errorf("another profile: %+v", out)
	}
	text, _ := c.call("render_flamegraph", openAt(t, c, "other.pb.gz").args(map[string]any{
		"explanations": ipcClaim(openAt(t, c, "other.pb.gz").nodeID(t, "b"), "2.5"), "out": "other.html"}))
	if !strings.Contains(text, "not the output of a capture with counters") {
		t.Errorf("reason: %s", text)
	}
}

func TestCounterClaimsOnACaptureWithoutPMU(t *testing.T) {
	_, c, r, _ := countersCapture(t, jobOpts{output: true}, "cpu")
	o := opened{c: c, handle: string(r.Profiles[0].Open.Handle), view: r.Profiles[0].Open.DefaultView}
	if out := renderIPC(t, o, "2.5"); len(out.Failures) != 1 || out.Failures[0].Code != "unavailable_fact" {
		t.Errorf("%+v", out)
	}
}

// Of the captures whose output a profile is, all must agree on their
// counters: byte-identical profiles of two captures with different
// counters have none.
func TestPickCounters(t *testing.T) {
	m := func(series, sum string) counterMatch {
		return counterMatch{series: series, counters: fileIdentity{Name: series + "-pmu.json", SHA256: sum}}
	}
	if _, why := pickCounters(nil); !strings.Contains(why, "not the output of a capture with counters") {
		t.Errorf("none: %q", why)
	}
	got, why := pickCounters([]counterMatch{m("a", "1"), m("b", "1")})
	if why != "" || got.counters.SHA256 != "1" {
		t.Errorf("agreeing: %+v %q", got, why)
	}
	if _, why := pickCounters([]counterMatch{m("a", "1"), m("b", "2")}); !strings.Contains(why, "different counters") {
		t.Errorf("disagreeing: %q", why)
	}
}

// The counters become facts: complete figures as measured, the rest
// unavailable with why.
func TestCounterFactsOf(t *testing.T) {
	raw := pmfixture.PMUBasic(t)
	doc, err := decodeCounters(raw, sumHex(raw))
	if err != nil {
		t.Fatal(err)
	}
	facts := counterFactsOf(doc)[pmfixture.PMUPID]
	for metric, want := range map[string]string{"ipc": "2.500", "cycles": "1000", "cache_misses_per_kinstr": "12.000"} {
		if got, ok := facts[metric].Canonical(); !ok || got != want {
			t.Errorf("%s = %s, want %s", metric, got, want)
		}
	}
	doc.Processes[0].Loss.Gaps = new(uint64(2))
	e := doc.Processes[0].Events["cycles"]
	e.Status = countersIncomplete
	doc.Processes[0].Events["cycles"] = e
	f := counterFactsOf(doc)[pmfixture.PMUPID]["cycles"]
	if _, ok := f.Canonical(); ok || !strings.HasPrefix(f.Reason, "incomplete:") || !strings.Contains(f.Reason, "2 gaps") {
		t.Errorf("incomplete cycles = %+v", f)
	}
	raw = pmfixture.PMUUnavailable(t)
	doc, _ = decodeCounters(raw, sumHex(raw))
	if f := counterFactsOf(doc)[pmfixture.PMUPID]["cycles"]; f.Reason != "no such device" {
		t.Errorf("unavailable cycles = %+v", f)
	}
}
