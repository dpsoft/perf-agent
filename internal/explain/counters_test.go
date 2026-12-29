package explain

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dpsoft/perf-agent/internal/profilemodel"
)

// testCounters are process 7's counters: IPC 2.5 and 1000 cycles measured,
// cache misses incomplete, branch misses unavailable.
func testCounters() Counters {
	return Counters{7: {
		profilemodel.MetricIPC:          profilemodel.RateFact(profilemodel.MetricIPC, 2500, 1000),
		profilemodel.MetricCycles:       profilemodel.CountFact(profilemodel.MetricCycles, 1000),
		profilemodel.MetricCacheMisses:  profilemodel.CounterUnavailable(profilemodel.MetricCacheMisses, "incomplete: estimate leaves out slices where it never ran"),
		profilemodel.MetricBranchMisses: profilemodel.CounterUnavailable(profilemodel.MetricBranchMisses, "no such device"),
	}}
}

func checkCounters(t *testing.T, c Counters, why, js string) Result {
	t.Helper()
	v, _ := cpuBasic(t)
	exps, _, err := Decode(json.RawMessage(js), DefaultLimits())
	if err != nil {
		t.Fatalf("Decode: %v\n%s", err, js)
	}
	return CheckWithCounters(v, c, why, exps, DefaultLimits())
}

// processClaim is one explanation of cpuBasic's node b with claim c1.
func processClaim(t *testing.T, claim string) string {
	_, b := cpuBasic(t)
	return one(b, "", claim)
}

func TestAProcessClaimPasses(t *testing.T) {
	r := checkCounters(t, testCounters(), "", processClaim(t,
		`{"id": "c1", "metric": "ipc", "scope": "process", "process": 7, "unit": "instructions/cycle", "value": 2.5}`))
	mustOK(t, r)
	got := r.Checked[0].Claims[0]
	if got.Value != "2.500" || got.Process == nil || *got.Process != 7 || got.Scope != ScopeProcess || got.Node != "" {
		t.Errorf("checked %+v", got)
	}
	r = checkCounters(t, testCounters(), "", processClaim(t,
		`{"id": "c1", "metric": "cycles", "scope": "process", "process": 7, "unit": "events", "value": 1000}`))
	mustOK(t, r)
}

func TestProcessClaimFailures(t *testing.T) {
	for _, c := range []struct {
		name, claim string
		code        Code
		in          string
	}{
		{"wrong ipc", `"metric": "ipc", "scope": "process", "process": 7, "unit": "instructions/cycle", "value": 2.6`, CodeValueMismatch, "2.500"},
		{"fractional count", `"metric": "cycles", "scope": "process", "process": 7, "unit": "events", "value": 1000.5`, CodeNotInteger, ""},
		{"unknown process", `"metric": "ipc", "scope": "process", "process": 8, "unit": "instructions/cycle", "value": 2.5`, CodeUnknownProcess, "process 8"},
		{"incomplete", `"metric": "cache_misses", "scope": "process", "process": 7, "unit": "events", "value": 30`, CodeUnavailableFact, "incomplete:"},
		{"unavailable", `"metric": "branch_misses", "scope": "process", "process": 7, "unit": "events", "value": 0`, CodeUnavailableFact, "no such device"},
		{"counter at node scope", `"metric": "ipc", "unit": "instructions/cycle", "value": 2.5`, CodeWrongScope, `"scope": "process"`},
		{"profile metric at process scope", `"metric": "self", "scope": "process", "process": 7, "unit": "nanoseconds", "value": 1`, CodeWrongScope, "node-level"},
		{"process scope with a node", `"metric": "ipc", "scope": "process", "process": 7, "node": "x", "unit": "instructions/cycle", "value": 2.5`, CodeWrongScope, "node"},
		{"process scope with no process", `"metric": "ipc", "scope": "process", "unit": "instructions/cycle", "value": 2.5`, CodeWrongScope, `"process"`},
		{"node scope with a process", `"metric": "self", "process": 7, "unit": "nanoseconds", "value": 1`, CodeWrongScope, `"process"`},
		{"process scope with a module", `"metric": "ipc", "scope": "process", "process": 7, "module": "", "unit": "instructions/cycle", "value": 2.5`, CodeModuleNotApplicable, ""},
		{"wrong unit", `"metric": "ipc", "scope": "process", "process": 7, "unit": "ratio", "value": 2.5`, CodeWrongUnit, "instructions/cycle"},
	} {
		r := checkCounters(t, testCounters(), "", processClaim(t, `{"id": "c1", `+c.claim+`}`))
		if len(r.Failures) != 1 || r.Failures[0].Code != c.code {
			t.Errorf("%s: failures %+v, want one %s", c.name, r.Failures, c.code)
			continue
		}
		f := r.Failures[0]
		if !strings.Contains(f.Message, c.in) && !(f.Engine != nil && f.Engine.Value == c.in) {
			t.Errorf("%s: %+v does not say %q", c.name, f, c.in)
		}
		if f.Engine != nil && f.Engine.Scope == ScopeProcess && (f.Engine.Process == nil || *f.Engine.Process != 7) {
			t.Errorf("%s: engine %+v does not name the process", c.name, f.Engine)
		}
	}
}

// With no counters for this profile, a process claim fails with why.
func TestAProcessClaimWithoutCounters(t *testing.T) {
	const why = "this profile is not the output of a capture with counters"
	r := checkCounters(t, nil, why, processClaim(t,
		`{"id": "c1", "metric": "ipc", "scope": "process", "process": 7, "unit": "instructions/cycle", "value": 2.5}`))
	if f := onlyFailure(t, r, CodeUnavailableFact); !strings.Contains(f.Message, why) {
		t.Errorf("failure %+v", f)
	}
	// Check is CheckWithCounters with none.
	v, b := cpuBasic(t)
	exps, _, _ := Decode(json.RawMessage(one(b, "", `{"id": "c1", "metric": "ipc", "scope": "process", "process": 7, "unit": "instructions/cycle", "value": 2.5}`)), DefaultLimits())
	onlyFailure(t, Check(v, exps, DefaultLimits()), CodeUnavailableFact)
}

// Two processes' claims each keep their own process through the result.
func TestTwoProcessesRoundTrip(t *testing.T) {
	c := testCounters()
	c[9] = map[string]profilemodel.Fact{profilemodel.MetricIPC: profilemodel.RateFact(profilemodel.MetricIPC, 1, 2)}
	_, b := cpuBasic(t)
	r := checkCounters(t, c, "", one(b, "",
		`{"id": "c1", "metric": "ipc", "scope": "process", "process": 7, "unit": "instructions/cycle", "value": 2.5}`,
		`{"id": "c2", "metric": "ipc", "scope": "process", "process": 9, "unit": "instructions/cycle", "value": 0.5}`))
	mustOK(t, r)
	got := r.Checked[0].Claims
	if *got[0].Process != 7 || *got[1].Process != 9 || got[1].Value != "0.500" {
		t.Errorf("claims %+v %+v", got[0], got[1])
	}
	b2, err := json.Marshal(got[1])
	if err != nil || !strings.Contains(string(b2), `"process":9`) {
		t.Errorf("wire %s (%v)", b2, err)
	}
}

func TestDecodeProcess(t *testing.T) {
	_, b := cpuBasic(t)
	for _, bad := range []string{"-1", "1.5", `"7"`, "4294967296", "null"} {
		js := one(b, "", fmt.Sprintf(`{"id": "c1", "metric": "ipc", "scope": "process", "process": %s, "unit": "instructions/cycle", "value": 2.5}`, bad))
		if _, _, err := Decode(json.RawMessage(js), DefaultLimits()); err == nil || !strings.Contains(err.Error(), "process") {
			t.Errorf("process %s: err = %v", bad, err)
		}
	}
	js := one(b, "", `{"id": "c1", "metric": "ipc", "scope": "process", "process": 4294967295, "unit": "instructions/cycle", "value": 2.5}`)
	exps, _, err := Decode(json.RawMessage(js), DefaultLimits())
	if err != nil || exps[0].Claims[0].Process == nil || *exps[0].Claims[0].Process != 4294967295 {
		t.Errorf("exps %+v, err %v", exps, err)
	}
}

func TestCounterMetricsAreClaimable(t *testing.T) {
	for _, m := range profilemodel.CounterMetrics() {
		if !slices.Contains(Metrics(), m) {
			t.Errorf("%s is not claimable", m)
		}
	}
}
