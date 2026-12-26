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
// says, and loss makes every measured event incomplete.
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
}
