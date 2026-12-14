package dwarfagent

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	gpprof "github.com/google/pprof/profile"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/symbolize"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
)

func requireRootForFollow(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
}

func allCPUs() []uint {
	cpus := make([]uint, runtime.NumCPU())
	for i := range cpus {
		cpus[i] = uint(i)
	}
	return cpus
}

func followProfiler(t *testing.T, root int) (*Profiler, *proctree.Tracker) {
	t.Helper()
	tr, err := proctree.Start(proctree.Config{RootTGID: uint32(root)})
	if err != nil {
		t.Fatalf("start tracker: %v", err)
	}
	sym, err := symbolize.NewLocalSymbolizer()
	if err != nil {
		t.Fatalf("symbolizer: %v", err)
	}
	p, err := NewProfilerWithMode(root, false, allCPUs(), nil, 99, nil, ModeEager, nil, nil, nil, sym, symbolize.NoopKernelSymbolizer{}, false, tr)
	if err != nil {
		t.Fatalf("profiler: %v", err)
	}
	tr.Run()
	t.Cleanup(func() {
		_ = tr.Freeze()
		_ = p.Close()
		_ = tr.Close()
		_ = sym.Close()
	})
	return p, tr
}

func parentOf(pid int) int {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return -1
	}
	rest := b[bytes.LastIndexByte(b, ')')+2:]
	f := strings.Fields(string(rest))
	ppid, _ := strconv.Atoi(f[1])
	return ppid
}

// Follow mode profiles the root's children with DWARF stacks: every sample
// label is a process of the tree, and each busy child's samples name its
// hot function.
func TestDWARFFollowModeProfilesChildren(t *testing.T) {
	requireRootForFollow(t)
	bin, _ := filepath.Abs("../../test/workloads/rust/target/release/rust-workload")
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("rust workload not built: %v", err)
	}
	root := exec.Command("/bin/sh", "-c", fmt.Sprintf("%s 10 2 & %s 10 2 & wait", bin, bin))
	if err := root.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Process.Kill(); _ = root.Wait() }()
	time.Sleep(300 * time.Millisecond)

	p, _ := followProfiler(t, root.Process.Pid)
	time.Sleep(4 * time.Second)

	var buf bytes.Buffer
	if err := p.Collect(&buf); err != nil {
		t.Fatalf("collect: %v", err)
	}
	prof, err := gpprof.Parse(&buf)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hot := map[string]bool{}
	labels := map[string]bool{}
	for _, s := range prof.Sample {
		if len(s.Label["pid"]) == 0 {
			t.Fatal("a follow-mode sample has no pid label")
		}
		pid := s.Label["pid"][0]
		labels[pid] = true
		for _, loc := range s.Location {
			for _, ln := range loc.Line {
				if ln.Function != nil && strings.Contains(ln.Function.Name, "cpu_intensive_work") {
					hot[pid] = true
				}
			}
		}
	}
	for pidStr := range labels {
		pid, _ := strconv.Atoi(pidStr)
		if pid != root.Process.Pid && parentOf(pid) != root.Process.Pid {
			t.Fatalf("sample labelled pid %d, which is not in the followed tree", pid)
		}
	}
	if len(hot) < 2 {
		t.Fatalf("cpu_intensive_work under %d child label(s) %v, want both children (labels %v)", len(hot), hot, labels)
	}
}

// lifecycleHelper builds and starts proctree's lifecycle workload, which
// announces "role=<name> pid=<n>" lines and waits on stdin between steps.
type lifecycleHelper struct {
	cmd   *exec.Cmd
	stdin *bufio.Writer
	lines *bufio.Scanner
	raw   interface{ Close() error }
}

func startLifecycleHelper(t *testing.T, args ...string) *lifecycleHelper {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "lifecycle")
	out, err := exec.Command("cc", "-O1", "-pthread", "-o", bin, "../../internal/proctree/testdata/lifecycle.c", "-ldl").CombinedOutput()
	if err != nil {
		t.Skipf("build lifecycle helper: %v: %s", err, out)
	}
	cmd := exec.Command(bin, args...)
	in, _ := cmd.StdinPipe()
	o, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return &lifecycleHelper{cmd: cmd, stdin: bufio.NewWriter(in), lines: bufio.NewScanner(o), raw: in}
}

func (h *lifecycleHelper) role(t *testing.T, name string) {
	t.Helper()
	for h.lines.Scan() {
		if strings.HasPrefix(h.lines.Text(), "role="+name+" ") {
			return
		}
	}
	t.Fatalf("lifecycle helper never announced %q", name)
}

func (h *lifecycleHelper) step() {
	_, _ = h.stdin.WriteString("\n")
	_ = h.stdin.Flush()
}

// mappedRange finds the executable range of the library whose path contains
// name in pid's address space.
func mappedRange(t *testing.T, pid int, name string) (uint64, bool) {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) >= 6 && strings.Contains(f[1], "x") && strings.Contains(f[5], name) {
			lo, _, _ := strings.Cut(f[0], "-")
			start, _ := strconv.ParseUint(lo, 16, 64)
			return start, true
		}
	}
	return 0, false
}

// liveRowStarts reads the VMA starts in pid's live pid_mappings rows.
func liveRowStarts(t *testing.T, s *session, pid uint32) map[uint64]bool {
	t.Helper()
	var n, id uint32
	if err := s.objs.PIDMappingLengthsMap().Lookup(pid, &n); err != nil {
		return nil
	}
	// The two lookups are not atomic: a refresh can drop or replace the
	// PID's rows between them. That is a state to poll past, not a failure.
	if err := s.objs.PIDMappingsMap().Lookup(pid, &id); err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return nil
		}
		t.Fatalf("pid_mappings: %v", err)
	}
	inner, err := ebpf.NewMapFromID(ebpf.MapID(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("inner: %v", err)
	}
	defer func() { _ = inner.Close() }()
	starts := map[uint64]bool{}
	for i := range n {
		row := make([]byte, ehmaps.PIDMappingByteSize)
		if err := inner.Lookup(i, &row); err != nil {
			if errors.Is(err, ebpf.ErrKeyNotExist) {
				return nil
			}
			t.Fatalf("row %d: %v", i, err)
		}
		starts[binary.LittleEndian.Uint64(row)] = true
	}
	return starts
}

// An exec of the same binary into different libraries is a full refresh:
// after it, the live rows hold the new library's range and not the old one.
func TestReexecSameBinaryReplacesLibraryRanges(t *testing.T) {
	requireRootForFollow(t)
	h := startLifecycleHelper(t, "reexec-dlopen", "0")
	h.role(t, "first")
	h.role(t, "loaded")
	pid := h.cmd.Process.Pid
	oldLib, ok := mappedRange(t, pid, "libm.so")
	if !ok {
		t.Skip("libm not mapped by the helper")
	}

	p, _ := followProfiler(t, pid)
	s := p.session
	waitRows := func(cond func(map[uint64]bool) bool) bool {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond(liveRowStarts(t, s, uint32(pid))) {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
		return false
	}
	if !waitRows(func(r map[uint64]bool) bool { return r[oldLib] }) {
		t.Fatal("the first image's libm range never reached pid_mappings")
	}

	h.step() // re-exec the same binary, which then loads libz
	h.role(t, "second")
	h.role(t, "loaded")
	newLib, ok := mappedRange(t, pid, "libz.so")
	if !ok {
		t.Skip("libz not mapped after the re-exec")
	}
	if !waitRows(func(r map[uint64]bool) bool { return r[newLib] && (!r[oldLib] || oldLib == newLib) }) {
		t.Fatalf("after the exec the live rows do not hold libz (%#x) without the old libm (%#x)", newLib, oldLib)
	}
	h.step()
}
