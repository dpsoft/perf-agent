package pyunwind

import (
	"errors"
	"os"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/unwind/interp"
)

// boundModule is a module instance with its own real py_procs map, as one
// driver session has.
func boundModule(t *testing.T) *module {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("needs root for BPF maps and ptrace")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("rlimit: %v", err)
	}
	spec, err := loadPywalk()
	if err != nil {
		t.Fatalf("pywalk spec: %v", err)
	}
	ms := spec.Maps["py_procs"]
	if ms == nil {
		t.Fatal("no py_procs in the pywalk object")
	}
	procs, err := ebpf.NewMap(ms.Copy())
	if err != nil {
		t.Fatalf("py_procs: %v", err)
	}
	m := Module().(*module)
	m.maps = &BPFMaps{PyProcs: procs}
	t.Cleanup(func() { _ = m.Close(); _ = procs.Close() })
	return m
}

func pyProcsHas(t *testing.T, m *module, pid uint32) bool {
	t.Helper()
	var info pyProcInfo
	err := m.maps.PyProcs.Lookup(&pid, &info)
	if errors.Is(err, ebpf.ErrKeyNotExist) {
		return false
	}
	if err != nil {
		t.Fatalf("py_procs lookup: %v", err)
	}
	return true
}

func refuseAll(func() error) (bool, error) { return false, nil }

func TestStaleFenceLeavesPyProcsAndResolverUntouched(t *testing.T) {
	resetResolvers(t)
	m := boundModule(t)
	cmd, _ := startLiveInterpreter(t)
	pid := uint32(cmd.Process.Pid)
	_, ok, err := m.Enroll(pid, refuseAll)
	if !ok || !errors.Is(err, interp.ErrStale) {
		t.Fatalf("Enroll = ok %v err %v, want recognised and ErrStale", ok, err)
	}
	if pyProcsHas(t, m, pid) {
		t.Fatal("py_procs written under a refused fence")
	}
	if resolverFor(pid) != nil {
		t.Fatal("resolver installed under a refused fence")
	}
}

// The transition lands between the two publications: py_procs is written
// under epoch 1, then the PID changes owner (whose detach removes this
// instance's row and resolver), and epoch 1's resolver install is refused.
func TestTransitionBetweenPyProcsAndResolverLeavesNothingStale(t *testing.T) {
	resetResolvers(t)
	cmd, _ := startLiveInterpreter(t)
	pid := uint32(cmd.Process.Pid)

	// Whether this CPython gets a resolver at all is decided by an open
	// enrolment on another instance, never by the fence under test.
	probe := boundModule(t)
	if _, ok, err := probe.Enroll(pid, interp.OpenFence); !ok || err != nil {
		t.Fatalf("probe enrol: ok %v err %v", ok, err)
	}
	if resolverFor(pid) == nil {
		t.Skip("this CPython has no measured code-object offsets, so no resolver is installed")
	}
	_ = probe.Close()

	m := boundModule(t)
	g1 := proctree.Gen{TGID: pid, StartNS: 1}
	g2 := proctree.Gen{TGID: pid, StartNS: 2}
	cur := g1
	owners := proctree.NewOwners(func(uint32) (proctree.Gen, bool, error) { return cur, true, nil })
	e1, _, err := owners.Adopt(g1, func() {})
	if err != nil {
		t.Fatal(err)
	}
	transitioned := false
	fence := func(publish func() error) (bool, error) {
		ran, err := owners.Fenced(pid, e1, publish)
		if !transitioned { // right after the py_procs write
			transitioned = true
			cur = g2
			if _, _, aerr := owners.Adopt(g2, func() { _ = m.Detach(pid) }); aerr != nil {
				t.Fatal(aerr)
			}
		}
		return ran, err
	}
	_, ok, err := m.Enroll(pid, fence)
	if !ok || !errors.Is(err, interp.ErrStale) {
		t.Fatalf("Enroll = ok %v err %v, want ErrStale from the refused resolver install", ok, err)
	}
	if pyProcsHas(t, m, pid) {
		t.Fatal("epoch 1's py_procs row survived the transition")
	}
	if resolverFor(pid) != nil {
		t.Fatal("epoch 1's resolver was installed after the transition")
	}
}

func TestTwoSessionsShareTheRegistry(t *testing.T) {
	resetResolvers(t)
	perf, offcpu := boundModule(t), boundModule(t)
	cmd, _ := startLiveInterpreter(t)
	pid := uint32(cmd.Process.Pid)
	for _, m := range []*module{perf, offcpu} {
		if _, ok, err := m.Enroll(pid, interp.OpenFence); !ok || err != nil {
			t.Fatalf("enrol: ok %v err %v", ok, err)
		}
	}
	hadResolver := resolverFor(pid) != nil
	if err := perf.Detach(pid); err != nil {
		t.Fatalf("detach perf: %v", err)
	}
	if !pyProcsHas(t, offcpu, pid) {
		t.Fatal("detaching one session removed the other's py_procs row")
	}
	if hadResolver && resolverFor(pid) == nil {
		t.Fatal("detaching one session removed the other's resolver")
	}
}

// A stale candidate ends the enrolment: ownership is already lost, so no
// later CPython image is tried and nothing overwrites the stale reason.
func TestStaleCandidateEndsTheEnrolment(t *testing.T) {
	defer func(f, g, h any) {
		findInterpreters = f.(func(uint32) ([]Interpreter, error))
		tableIDForMapping = g.(func(uint32, string) (uint64, error))
		attachProcess = h.(func(uint32, string, uint64, *BPFMaps, interp.Fence) (Result, error))
	}(findInterpreters, tableIDForMapping, attachProcess)

	findInterpreters = func(uint32) ([]Interpreter, error) {
		return []Interpreter{{Path: "/a/libpython3.12.so"}, {Path: "/b/libpython3.12.so"}}, nil
	}
	tableIDForMapping = func(_ uint32, path string) (uint64, error) {
		if path == "/b/libpython3.12.so" {
			return 0, errors.New("not mapped any more")
		}
		return 1, nil
	}
	triedB := false
	attachProcess = func(_ uint32, path string, _ uint64, _ *BPFMaps, _ interp.Fence) (Result, error) {
		if path == "/b/libpython3.12.so" {
			triedB = true
			return Result{Refused: "no thread holds state", Reason: ErrNoThreadHasState}, nil
		}
		return Result{Refused: "owner changed during enrolment", Reason: interp.ErrStale}, nil
	}

	_, found, res, err := EnrollTarget(7, &BPFMaps{}, interp.OpenFence)
	if err != nil || !found || !errors.Is(res.Reason, interp.ErrStale) {
		t.Fatalf("EnrollTarget = found %v res %+v err %v, want the stale result", found, res, err)
	}
	if triedB {
		t.Fatal("a later candidate was tried after ownership was lost")
	}

	m := Module().(*module)
	m.maps = &BPFMaps{PyProcs: &ebpf.Map{}}
	if _, ok, err := m.Enroll(7, interp.OpenFence); !ok || !errors.Is(err, interp.ErrStale) {
		t.Fatalf("module.Enroll = ok %v err %v, want ErrStale", ok, err)
	}
}
