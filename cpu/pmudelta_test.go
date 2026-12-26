package cpu

import (
	"os"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"
	"kernel.org/pub/linux/libs/security/libcap/cap"
)

// requirePMUCaps skips unless the process may load BPF programs and open
// hardware counters: root, or CAP_SYS_ADMIN, CAP_BPF and CAP_PERFMON in the
// permitted set of a setcap'd test binary.
func requirePMUCaps(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		return
	}
	set := cap.GetProc()
	for _, c := range []cap.Value{cap.SYS_ADMIN, cap.BPF, cap.PERFMON} {
		have, err := set.GetFlag(cap.Permitted, c)
		if err != nil {
			t.Skipf("check caps: %v", err)
		}
		if !have {
			t.Skipf("%v not in permitted set; run as root or setcap the test binary", c)
		}
	}
	if err := set.SetFlag(cap.Effective, true, cap.SYS_ADMIN, cap.BPF, cap.PERFMON); err != nil {
		t.Fatalf("raise capabilities: %v", err)
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("remove memlock: %v", err)
	}
}

// pmuStep is one sched_switch's reads, as the test harness takes them.
type pmuStep struct {
	Err [3]int64
	Cur [3]uint64
}

type pmuResult struct {
	Out      [3]uint64
	Measured uint32
	_        uint32
}

// ok is a step whose three reads all succeed with these counter values.
func ok(c, i, m uint64) pmuStep { return pmuStep{Cur: [3]uint64{c, i, m}} }

// failing is a step where read number which fails and the others succeed.
func failing(which int, c, i, m uint64) pmuStep {
	s := ok(c, i, m)
	s.Err[which] = -2 // -ENOENT, as an empty PERF_EVENT_ARRAY slot returns
	return s
}

// TestPMUAdvance runs the production pmu_advance, compiled into a syscall
// program, over sequences of reads. A slice is charged only when it lies
// between two reads of the same CPU that both succeeded for every counter;
// anything else is unmeasured and charges nothing.
func TestPMUAdvance(t *testing.T) {
	requirePMUCaps(t)

	type want struct {
		measured bool
		out      [3]uint64
	}
	none := want{}
	tests := []struct {
		name  string
		steps []pmuStep
		want  []want
	}{
		{
			name:  "first read only sets the baseline",
			steps: []pmuStep{ok(1000, 2000, 30)},
			want:  []want{none},
		},
		{
			name:  "two good reads charge the difference",
			steps: []pmuStep{ok(1000, 2000, 30), ok(1600, 3200, 33)},
			want:  []want{none, {true, [3]uint64{600, 1200, 3}}},
		},
		{
			name: "one counter failing leaves the slice and the next unmeasured",
			steps: []pmuStep{
				ok(1000, 2000, 30),
				failing(1, 1500, 9999, 31),
				ok(5000, 9000, 70), // counts since the failure belong to nobody
				ok(5100, 9300, 71),
			},
			want: []want{none, none, none, {true, [3]uint64{100, 300, 1}}},
		},
		{
			name: "a counter going backwards is a gap",
			steps: []pmuStep{
				ok(1000, 2000, 30),
				ok(900, 2100, 31),
				ok(1000, 2300, 32),
			},
			want: []want{none, none, {true, [3]uint64{100, 200, 1}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objs pmudeltaObjects
			if err := loadPmudeltaObjects(&objs, nil); err != nil {
				t.Fatalf("load: %v", err)
			}
			defer func() { _ = objs.Close() }()

			for i, step := range tt.steps {
				ret, err := objs.PmuAdvanceStep.Run(&ebpf.RunOptions{Context: step})
				if err != nil || ret != 0 {
					t.Fatalf("step %d: run ret=%d err=%v", i, ret, err)
				}
				var got pmuResult
				if err := objs.TestResult.Lookup(uint32(0), &got); err != nil {
					t.Fatalf("step %d: lookup: %v", i, err)
				}
				w := tt.want[i]
				if (got.Measured != 0) != w.measured || got.Out != w.out {
					t.Errorf("step %d: measured=%v out=%v, want measured=%v out=%v",
						i, got.Measured != 0, got.Out, w.measured, w.out)
				}
			}
		})
	}
}
