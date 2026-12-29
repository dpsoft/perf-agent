package cpu

import (
	"math/big"
	"os"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"
	"kernel.org/pub/linux/libs/security/libcap/cap"
	"pgregory.net/rapid"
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

// pmuRead is one counter's value as bpf_perf_event_read_value returns it.
type pmuRead struct{ Counter, Enabled, Running uint64 }

// pmuStep is one sched_switch's reads, as the test harness takes them.
type pmuStep struct {
	Mask uint32
	_    uint32
	Err  [4]int64
	Cur  [4]pmuRead
}

type pmuDelta struct{ DC, DE, DR uint64 }

type pmuResult struct {
	Out      [4]pmuDelta
	Measured uint32
	_        uint32
}

const allEvents = 0b1111

// full is a read whose counter ran the whole time it was enabled.
func full(counter, t uint64) pmuRead { return pmuRead{counter, t, t} }

// ok is a step where every event reads successfully, each counter running
// for all of its enabled time t.
func ok(t uint64, c, i, m, b uint64) pmuStep {
	return pmuStep{Mask: allEvents, Cur: [4]pmuRead{full(c, t), full(i, t), full(m, t), full(b, t)}}
}

// failing is s with read number which failing.
func failing(which int, s pmuStep) pmuStep {
	s.Err[which] = -2 // -ENOENT, as an empty PERF_EVENT_ARRAY slot returns
	return s
}

// d is a fully measured delta: the counter ran for all of t.
func d(dc, t uint64) pmuDelta { return pmuDelta{dc, t, t} }

// TestPMUAdvance runs the production pmu_advance, compiled into a syscall
// program, over sequences of reads. A slice is charged only when it lies
// between two reads of the same CPU that both succeeded for every present
// counter; anything else is unmeasured and charges nothing.
func TestPMUAdvance(t *testing.T) {
	requirePMUCaps(t)

	type want struct {
		measured bool
		out      [4]pmuDelta
	}
	none := want{}
	tests := []struct {
		name  string
		steps []pmuStep
		want  []want
	}{
		{
			name:  "first read only sets the baseline",
			steps: []pmuStep{ok(10, 1000, 2000, 30, 5)},
			want:  []want{none},
		},
		{
			name:  "two good reads charge the difference",
			steps: []pmuStep{ok(10, 1000, 2000, 30, 5), ok(70, 1600, 3200, 33, 9)},
			want:  []want{none, {true, [4]pmuDelta{d(600, 60), d(1200, 60), d(3, 60), d(4, 60)}}},
		},
		{
			name: "one counter failing leaves the slice and the next unmeasured",
			steps: []pmuStep{
				ok(10, 1000, 2000, 30, 5),
				failing(1, ok(20, 1500, 9999, 31, 6)),
				ok(30, 5000, 9000, 70, 7), // counts since the failure belong to nobody
				ok(40, 5100, 9300, 71, 8),
			},
			want: []want{none, none, none, {true, [4]pmuDelta{d(100, 10), d(300, 10), d(1, 10), d(1, 10)}}},
		},
		{
			name: "a counter going backwards is a gap",
			steps: []pmuStep{
				ok(10, 1000, 2000, 30, 5),
				ok(20, 900, 2100, 31, 6),
				ok(30, 1000, 2300, 32, 7),
			},
			want: []want{none, none, {true, [4]pmuDelta{d(100, 10), d(200, 10), d(1, 10), d(1, 10)}}},
		},
		{
			name: "a failing event outside the mask is ignored",
			steps: func() []pmuStep {
				a, b := ok(10, 1000, 2000, 30, 0), ok(20, 1100, 2200, 31, 0)
				a.Mask, b.Mask = 0b0111, 0b0111
				a.Err[3], b.Err[3] = -2, -2
				return []pmuStep{a, b}
			}(),
			want: []want{none, {true, [4]pmuDelta{d(100, 10), d(200, 10), d(1, 10), {}}}},
		},
		{
			name: "a multiplexed slice reports enabled and running apart",
			steps: []pmuStep{
				{Mask: allEvents, Cur: [4]pmuRead{{100, 10, 10}, {200, 10, 10}, {3, 10, 5}, {4, 10, 0}}},
				{Mask: allEvents, Cur: [4]pmuRead{{300, 30, 30}, {600, 30, 30}, {7, 30, 15}, {4, 30, 0}}},
			},
			want: []want{none, {true, [4]pmuDelta{d(200, 20), d(400, 20), {4, 20, 10}, {0, 20, 0}}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := openPmudelta(t)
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

func openPmudelta(t *testing.T) *pmudeltaObjects {
	t.Helper()
	var objs pmudeltaObjects
	if err := loadPmudeltaObjects(&objs, nil); err != nil {
		t.Fatalf("load: %v", err)
	}
	t.Cleanup(func() { _ = objs.Close() })
	return &objs
}

type mulDivStep struct{ A, B, C uint64 }

// TestPMUMulDiv checks pmu_mul_div against exact arithmetic: a*b/c never
// wraps, so a multiplexed slice's estimate is exact even when dc*de does
// not fit in 64 bits.
func TestPMUMulDiv(t *testing.T) {
	requirePMUCaps(t)
	objs := openPmudelta(t)

	run := func(a, b, c uint64) uint64 {
		ret, err := objs.PmuMulDivStep.Run(&ebpf.RunOptions{Context: mulDivStep{a, b, c}})
		if err != nil || ret != 0 {
			t.Fatalf("run(%d,%d,%d) ret=%d err=%v", a, b, c, ret, err)
		}
		var got uint64
		if err := objs.TestMulDiv.Lookup(uint32(0), &got); err != nil {
			t.Fatalf("lookup: %v", err)
		}
		return got
	}

	if got := run(5, 7, 0); got != 0 {
		t.Errorf("c=0: got %d, want 0", got)
	}
	rapid.Check(t, func(rt *rapid.T) {
		a := rapid.Uint64Range(0, 1<<63-1).Draw(rt, "a")
		b := rapid.Uint64Range(0, 1<<63-1).Draw(rt, "b")
		// The smallest c whose quotient still fits in 63 bits.
		prod := new(big.Int).Mul(new(big.Int).SetUint64(a), new(big.Int).SetUint64(b))
		cmin := new(big.Int).Rsh(prod, 63).Uint64() + 1
		c := rapid.Uint64Range(cmin, 1<<63-1).Draw(rt, "c")
		exact := prod.Quo(prod, new(big.Int).SetUint64(c))
		if got, want := run(a, b, c), exact.Uint64(); got != want {
			rt.Fatalf("mul_div(%d,%d,%d) = %d, want %d", a, b, c, got, want)
		}
	})
}

type accStep struct {
	Mask uint32
	_    uint32
	D    [4]pmuDelta
}

// pmuAcc mirrors struct pmu_acc.
type pmuAcc struct {
	Raw, Estimate, Enabled, Running, Unmeasured [4]uint64
}

// TestPMUAccumulate checks how one measured slice adds to a process's
// totals: raw counts always; an estimate scaled by enabled/running when the
// counter ran; enabled time with no running time as unmeasured.
func TestPMUAccumulate(t *testing.T) {
	requirePMUCaps(t)
	objs := openPmudelta(t)

	steps := []accStep{
		// cycles ran the whole slice: the estimate is the count.
		{Mask: allEvents, D: [4]pmuDelta{d(500, 10), d(0, 10), {100, 10, 5}, {9, 7, 0}}},
		// cycles again, multiplexed: 30 counted in a third of the time.
		{Mask: allEvents, D: [4]pmuDelta{{30, 9, 3}, d(0, 10), {}, {}}},
		// branch misses absent from the group: nothing accrues for it.
		{Mask: 0b0111, D: [4]pmuDelta{{}, {}, {}, {50, 5, 5}}},
	}
	for i, s := range steps {
		ret, err := objs.PmuAccumulateStep.Run(&ebpf.RunOptions{Context: s})
		if err != nil || ret != 0 {
			t.Fatalf("step %d: run ret=%d err=%v", i, ret, err)
		}
	}
	var got pmuAcc
	if err := objs.TestAcc.Lookup(uint32(0), &got); err != nil {
		t.Fatalf("lookup: %v", err)
	}
	want := pmuAcc{
		Raw:        [4]uint64{530, 0, 100, 9},
		Estimate:   [4]uint64{590, 0, 200, 0}, // a valid zero count stays 0
		Enabled:    [4]uint64{19, 20, 10, 7},
		Running:    [4]uint64{13, 20, 5, 0},
		Unmeasured: [4]uint64{0, 0, 0, 7},
	}
	if got != want {
		t.Errorf("accumulated\n got %+v\nwant %+v", got, want)
	}
}
