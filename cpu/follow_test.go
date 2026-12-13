package cpu

import (
	"bufio"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dpsoft/perf-agent/internal/proctree"
)

// Follow mode admits the followed set only: a spinning descendant of the
// root has metrics, an unrelated spinner has none.
func TestPMUFollowModeAdmitsFollowedOnly(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	root := exec.Command("/bin/sh", "-c", "while :; do :; done & echo $!; wait")
	out, err := root.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Process.Kill(); _ = root.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	a, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscallKill(a) }()

	tr, err := proctree.Start(proctree.Config{RootTGID: uint32(root.Process.Pid)})
	if err != nil {
		t.Fatalf("start tracker: %v", err)
	}
	defer func() { _ = tr.Close() }()
	cpus := make([]uint, runtime.NumCPU())
	for i := range cpus {
		cpus[i] = uint(i)
	}
	m, err := NewPMUMonitor(root.Process.Pid, false, cpus, tr)
	if err != nil {
		t.Fatalf("pmu: %v", err)
	}
	defer m.Close()
	tr.Run()

	b := exec.Command("/bin/sh", "-c", "while :; do :; done") // the test's child, not the root's
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Process.Kill(); _ = b.Wait() }()
	time.Sleep(2 * time.Second)

	metrics := m.collector.GetAllMetrics()
	if metrics[uint32(a)] == nil {
		t.Fatalf("followed spinner %d has no metrics (have %d pids)", a, len(metrics))
	}
	if metrics[uint32(b.Process.Pid)] != nil {
		t.Fatalf("unfollowed spinner %d has metrics", b.Process.Pid)
	}
}

func syscallKill(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
