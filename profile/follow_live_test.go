package profile

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	gpprof "github.com/google/pprof/profile"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/symbolize"
)

// A followed child's samples are labelled with its pid and carry user
// frames: follow mode sets collect_user, which the per-PID config used to.
func TestFPFollowSamplesCarryUserStacks(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	tr, err := proctree.Start(proctree.Config{RootTGID: uint32(os.Getpid())})
	if err != nil {
		t.Fatalf("start tracker: %v", err)
	}
	defer func() { _ = tr.Close() }()
	sym, err := symbolize.NewLocalSymbolizer()
	if err != nil {
		t.Fatalf("symbolizer: %v", err)
	}
	defer func() { _ = sym.Close() }()
	cpus := make([]uint, runtime.NumCPU())
	for i := range cpus {
		cpus[i] = uint(i)
	}
	pr, err := NewProfiler(0, false, cpus, nil, 99, nil, nil, nil, sym, nil, false, tr)
	if err != nil {
		t.Fatalf("profiler: %v", err)
	}
	defer pr.Close()
	tr.Run()

	spin := exec.Command("/bin/sh", "-c", "while :; do :; done")
	if err := spin.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = spin.Process.Kill(); _ = spin.Wait() }()
	time.Sleep(1500 * time.Millisecond)

	var buf bytes.Buffer
	if err := pr.Collect(&buf); err != nil {
		t.Fatalf("collect: %v", err)
	}
	p, err := gpprof.Parse(&buf)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := checkFollowedUserStacks(p, fmt.Sprint(spin.Process.Pid)); err != nil {
		t.Fatal(err)
	}
}

// checkFollowedUserStacks requires the CPU samples labelled with pid to
// have a user location, by weight: samples are aggregated per stack, so a
// row's value, not the row, is what counts. Some weight must carry a user
// stack, and at most one tick (the profile's period) or 2% of the pid's
// weight may lack one. A tick taken while the child is in its fork or exec
// path can have no usable user stack; the spin loop itself runs in user mode.
func checkFollowedUserStacks(p *gpprof.Profile, pid string) error {
	var total, withUser int64
	for _, s := range p.Sample {
		if len(s.Label["pid"]) == 0 || s.Label["pid"][0] != pid {
			continue
		}
		if len(s.Label["comm"]) == 0 || s.Label["comm"][0] == "" {
			return fmt.Errorf("a followed sample has no comm label")
		}
		total += s.Value[0]
		for _, loc := range s.Location {
			if loc.Address != 0 && loc.Address < 0xffff800000000000 {
				withUser += s.Value[0]
				break
			}
		}
	}
	switch missing := total - withUser; {
	case total == 0:
		return fmt.Errorf("no sample labelled pid=%s among %d samples", pid, len(p.Sample))
	case withUser == 0:
		return fmt.Errorf("no followed sample of pid=%s has a user location", pid)
	case missing > max(p.Period, total/50):
		return fmt.Errorf("%d of %d ns of pid=%s have no user location", missing, total, pid)
	}
	return nil
}
