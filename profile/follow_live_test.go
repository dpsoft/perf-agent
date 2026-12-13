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
	want := fmt.Sprint(spin.Process.Pid)
	labelled, withUser := 0, 0
	for _, s := range p.Sample {
		if len(s.Label["pid"]) == 0 || s.Label["pid"][0] != want {
			continue
		}
		labelled++
		if s.Label["comm"][0] == "" {
			t.Fatal("a followed sample has no comm label")
		}
		for _, loc := range s.Location {
			if loc.Address != 0 && loc.Address < 0xffff800000000000 {
				withUser++
				break
			}
		}
	}
	if labelled == 0 {
		t.Fatalf("no sample labelled pid=%s among %d samples", want, len(p.Sample))
	}
	// A tick that lands inside the child's execve, before the new image has
	// a user stack, has no user location; the spin loop itself runs in user
	// mode. So all but a sliver of the followed samples must have one.
	if missing := labelled - withUser; missing > max(1, labelled/50) {
		t.Fatalf("%d of %d followed samples have a user location", withUser, labelled)
	}
}
