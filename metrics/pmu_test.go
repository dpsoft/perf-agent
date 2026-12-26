package metrics

import (
	"testing"

	"pgregory.net/rapid"
)

var eventNames = [4]string{"cycles", "instructions", "cache_misses", "branch_misses"}

func allPresent() [4]EventAvail {
	var a [4]EventAvail
	for i, n := range eventNames {
		a[i] = EventAvail{Name: n, Present: true}
	}
	return a
}

// drawInput draws one process's totals: any event may be absent, never
// scheduled, or measured, and any loss may have happened.
func drawInput(t *rapid.T) PMUInput {
	var in PMUInput
	in.Avail = allPresent()
	for i := range 4 {
		switch rapid.IntRange(0, 2).Draw(t, "kind") {
		case 0: // absent from the group
			in.Avail[i] = EventAvail{Name: eventNames[i], Reason: "operation not supported"}
		case 1: // enabled but never on the PMU; whatever raw says is noise
			in.Enabled[i] = rapid.Uint64Range(1, 1e9).Draw(t, "enabled")
			in.Unmeasured[i] = in.Enabled[i]
			in.Raw[i] = rapid.Uint64Range(0, 1e6).Draw(t, "noise")
		case 2:
			in.Enabled[i] = rapid.Uint64Range(1, 1e9).Draw(t, "enabled")
			in.Running[i] = rapid.Uint64Range(1, in.Enabled[i]).Draw(t, "running")
			if rapid.Bool().Draw(t, "counted") {
				in.Raw[i] = rapid.Uint64Range(1, 1e12).Draw(t, "raw")
			}
			in.Estimate[i] = in.Raw[i] * (in.Enabled[i] / in.Running[i])
			if rapid.Bool().Draw(t, "partly unmeasured") {
				// Slices where it never ran, beside the ones it ran in.
				in.Unmeasured[i] = rapid.Uint64Range(1, 1e9).Draw(t, "unmeasured")
				in.Enabled[i] += in.Unmeasured[i]
			}
		}
	}
	if rapid.Bool().Draw(t, "loss") {
		in.Loss.Gaps = rapid.Uint64Range(1, 10).Draw(t, "gaps")
	}
	return in
}

func measured(e PMUEvent) bool { return e.Status != PMUUnavailable }

var ratioOperands = map[string][2]string{
	"ipc":                      {"instructions", "cycles"},
	"cache_misses_per_kinstr":  {"cache_misses", "instructions"},
	"branch_misses_per_kinstr": {"branch_misses", "instructions"},
}

// A ratio is reported exactly when both of its operands were measured and
// the denominator counted something; it is then as trustworthy as the less
// trustworthy operand, and a valid zero numerator is a ratio of 0.
func TestPMURatiosOnlyFromMeasuredOperands(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		in := drawInput(t)
		out := BuildPMU(in)
		for name, ops := range ratioOperands {
			num, den := out.Events[ops[0]], out.Events[ops[1]]
			r, ok := out.Ratios[name]
			want := measured(num) && measured(den) && den.Raw > 0
			if ok != want {
				t.Fatalf("%s present=%v, want %v (num %+v, den %+v)", name, ok, want, num, den)
			}
			if !ok {
				continue
			}
			if r.Status != worse(num.Status, den.Status) {
				t.Fatalf("%s status %s, operands %s and %s", name, r.Status, num.Status, den.Status)
			}
			if num.Raw == 0 && r.Value != 0 {
				t.Fatalf("%s = %v with a zero numerator", name, r.Value)
			}
		}
	})
}

// An event that never ran on the PMU is unavailable, whatever its raw count
// says. Loss makes every measured event incomplete, and so does enabled
// time the counter never ran in: its estimate cannot cover those slices.
func TestPMUStatusRules(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		in := drawInput(t)
		out := BuildPMU(in)
		lossy := in.Loss.Gaps > 0
		for i, name := range eventNames {
			e := out.Events[name]
			switch {
			case !in.Avail[i].Present:
				if e.Status != PMUUnavailable || e.Reason != in.Avail[i].Reason {
					t.Fatalf("%s absent: %+v", name, e)
				}
			case in.Running[i] == 0:
				if e.Status != PMUUnavailable || e.Reason != "never scheduled" || e.Raw != 0 || e.Estimate != 0 {
					t.Fatalf("%s never scheduled: %+v", name, e)
				}
			case lossy:
				if e.Status != PMUIncomplete {
					t.Fatalf("%s with loss: %+v", name, e)
				}
			case in.Unmeasured[i] > 0:
				if e.Status != PMUIncomplete || e.Reason != "estimate leaves out slices where it never ran" {
					t.Fatalf("%s partly unmeasured: %+v", name, e)
				}
			default:
				if e.Status != PMUOK || e.Raw != in.Raw[i] || e.Estimate != in.Estimate[i] {
					t.Fatalf("%s measured: %+v from %+v", name, e, in)
				}
			}
		}
	})
}

func TestPMUProcessStatus(t *testing.T) {
	none := PMUInput{Avail: allPresent()}
	for i := range none.Avail {
		none.Avail[i].Present = false
		none.Avail[i].Reason = "no such device"
	}
	if got := BuildPMU(none).Status; got != PMUUnavailable {
		t.Errorf("nothing counted: status %s, want unavailable", got)
	}

	// One event unavailable does not make a process with measured events
	// unavailable.
	some := PMUInput{Avail: allPresent()}
	some.Avail[3] = EventAvail{Name: "branch_misses", Reason: "operation not supported"}
	for i := range 3 {
		some.Raw[i], some.Estimate[i], some.Enabled[i], some.Running[i] = 10, 10, 5, 5
	}
	if got := BuildPMU(some).Status; got != PMUOK {
		t.Errorf("three events measured: status %s, want ok", got)
	}
	some.Loss.InsertFailures = 1
	if got := BuildPMU(some).Status; got != PMUIncomplete {
		t.Errorf("with loss: status %s, want incomplete", got)
	}
	some.Loss = PMULoss{FreezeIncomplete: true}
	if got := BuildPMU(some).Status; got != PMUIncomplete {
		t.Errorf("with an incomplete freeze: status %s, want incomplete", got)
	}
	some.Loss = PMULoss{LiveRead: true}
	if got := BuildPMU(some).Status; got != PMUIncomplete {
		t.Errorf("read while counting: status %s, want incomplete", got)
	}
}

// A process is as trustworthy as its least trustworthy measured event.
func TestPMUProcessStatusFollowsItsEvents(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		in := drawInput(t)
		out := BuildPMU(in)
		want := PMUUnavailable
		for _, e := range out.Events {
			if e.Status == PMUUnavailable {
				continue
			}
			if want == PMUUnavailable {
				want = e.Status
			} else {
				want = worse(want, e.Status)
			}
		}
		if out.Status != want {
			t.Fatalf("process status %s, events %+v", out.Status, out.Events)
		}
	})
}

// One slice where cache misses never ran, then one where they ran half the
// time: the estimate covers the second slice only, so it is incomplete,
// and so is every ratio over it.
func TestPMUEstimateWithAnUnmeasuredSliceIsIncomplete(t *testing.T) {
	in := PMUInput{Avail: allPresent()}
	for i := range 4 {
		in.Raw[i], in.Estimate[i], in.Enabled[i], in.Running[i] = 100, 100, 1000, 1000
	}
	in.Raw[2], in.Running[2] = 30, 500
	in.Estimate[2] = 60
	in.Unmeasured[2] = 1000
	in.Enabled[2] = 2000
	out := BuildPMU(in)
	if e := out.Events["cache_misses"]; e.Status != PMUIncomplete || e.Reason == "" {
		t.Errorf("cache misses = %+v, want incomplete with a reason", e)
	}
	if out.Events["cycles"].Status != PMUOK {
		t.Errorf("cycles = %+v, want ok", out.Events["cycles"])
	}
	if out.Status != PMUIncomplete {
		t.Errorf("process status %s, want incomplete", out.Status)
	}
	if r := out.Ratios["cache_misses_per_kinstr"]; r.Status != PMUIncomplete {
		t.Errorf("cache misses per kinstr = %+v, want incomplete", r)
	}
}
