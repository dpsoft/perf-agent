package profile

import (
	"os"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"
	"kernel.org/pub/linux/libs/security/libcap/cap"
)

// TestPerfDwarfLoads loads the perf_dwarf BPF program and asserts the kernel
// verifier accepts it. Run via `sudo make test-unit` or on a capped binary;
// skipped otherwise.
//
// Smoke test for the perf_dwarf BPF program: exercises nothing user-visible but catches
// arch-specific verifier regressions (e.g. an arm64 port that passes
// `go generate` but emits verifier-invalid BPF). Per-arch coverage comes
// from running this test under the matching arch's CI runner.
func TestPerfDwarfLoads(t *testing.T) {
	requireBPFCaps(t)

	objs, err := LoadPerfDwarf(false, false, nil)
	if err != nil {
		t.Fatalf("load perf_dwarf: %v", err)
	}
	t.Cleanup(func() { _ = objs.Close() })

	if objs.Program() == nil {
		t.Fatal("Program() returned nil after successful load")
	}
	if objs.RingbufMap() == nil {
		t.Fatal("RingbufMap() returned nil after successful load")
	}
}

// requireBPFCaps skips the test unless the process can load BPF programs.
// Root bypasses the check; otherwise we look for CAP_BPF in the permitted
// set, which is what's needed to raise it into effective.
func requireBPFCaps(t *testing.T) {
	t.Helper()
	if os.Getuid() == 0 {
		return
	}
	caps := cap.GetProc()
	have, err := caps.GetFlag(cap.Permitted, cap.BPF)
	if err != nil {
		t.Skipf("check caps: %v", err)
	}
	if !have {
		t.Skip("CAP_BPF not in permitted set; run as root or setcap the test binary")
	}
	// Having CAP_BPF alone isn't enough — LoadPerfDwarf also raises
	// CAP_PERFMON/SYS_PTRACE/etc. Check those too to avoid confusing
	// "set capabilities" failures inside the loader.
	for _, c := range []cap.Value{cap.SYS_ADMIN, cap.PERFMON, cap.SYS_PTRACE, cap.CHECKPOINT_RESTORE} {
		have, err := caps.GetFlag(cap.Permitted, c)
		if err != nil {
			t.Skipf("check caps: %v", err)
		}
		if !have {
			t.Skipf("%v not in permitted set", c)
		}
	}
}

// raiseForLoad promotes the permitted capabilities and lifts the memlock
// limit, as LoadPerfDwarf does before it loads.
func raiseForLoad(t *testing.T) {
	t.Helper()
	caps := cap.GetProc()
	if err := caps.SetFlag(cap.Effective, true, cap.SYS_ADMIN, cap.BPF, cap.PERFMON); err != nil {
		t.Fatalf("set capabilities: %v", err)
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("remove memlock: %v", err)
	}
}

// TestPerfDwarfLoadsInFollowMode loads both DWARF objects with follow_mode
// set, through the interpreter gate, and requires the interpreter arm to
// survive: follow mode must not cost the verifier the handoff.
func TestPerfDwarfLoadsInFollowMode(t *testing.T) {
	requireBPFCaps(t)
	raiseForLoad(t)

	var perf perf_dwarfObjects
	err := loadWithInterpGate("perf_dwarf", func() (*ebpf.CollectionSpec, error) {
		spec, err := loadPerf_dwarf()
		if err != nil {
			return nil, err
		}
		return spec, spec.Variables["follow_mode"].Set(true)
	}, func(spec *ebpf.CollectionSpec) error { return spec.LoadAndAssign(&perf, nil) })
	if err != nil {
		t.Fatalf("load perf_dwarf in follow mode: %v", err)
	}
	t.Cleanup(func() { _ = perf.Close() })
	if perf.Followed == nil {
		t.Fatal("perf_dwarf has no followed map")
	}
	if _, enabled, reason := InterpState(); !enabled {
		t.Fatalf("perf_dwarf lost the interpreter arm in follow mode: %s", reason)
	}

	var off offcpu_dwarfObjects
	err = loadWithInterpGate("offcpu_dwarf", func() (*ebpf.CollectionSpec, error) {
		spec, err := loadOffcpu_dwarf()
		if err != nil {
			return nil, err
		}
		return spec, spec.Variables["follow_mode"].Set(true)
	}, func(spec *ebpf.CollectionSpec) error { return spec.LoadAndAssign(&off, nil) })
	if err != nil {
		t.Fatalf("load offcpu_dwarf in follow mode: %v", err)
	}
	t.Cleanup(func() { _ = off.Close() })
	if off.Followed == nil {
		t.Fatal("offcpu_dwarf has no followed map")
	}
	if _, enabled, reason := InterpState(); !enabled {
		t.Fatalf("offcpu_dwarf lost the interpreter arm in follow mode: %s", reason)
	}
}
