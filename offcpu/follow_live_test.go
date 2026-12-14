package offcpu

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	gpprof "github.com/google/pprof/profile"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/symbolize"
)

// A followed child that blocks is admitted by the followed set and its
// off-CPU samples are labelled with its pid and comm.
func TestOffCPUFollowAdmitsAndLabelsAFollowedChild(t *testing.T) {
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
	pr, err := NewProfiler(0, false, nil, nil, sym, nil, false, tr)
	if err != nil {
		t.Fatalf("profiler: %v", err)
	}
	defer pr.Close()
	tr.Run()

	blocker := exec.Command("/bin/sh", "-c", "while :; do read -t 0.02 x </dev/zero >/dev/null 2>&1 || sleep 0.02; done")
	if err := blocker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Process.Kill(); _ = blocker.Wait() }()
	time.Sleep(1500 * time.Millisecond)

	var buf bytes.Buffer
	if err := pr.Collect(&buf); err != nil {
		t.Fatalf("collect: %v", err)
	}
	p, err := gpprof.Parse(&buf)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := fmt.Sprint(blocker.Process.Pid)
	for _, s := range p.Sample {
		if len(s.Label["pid"]) > 0 && s.Label["pid"][0] == want && len(s.Label["comm"]) > 0 && s.Label["comm"][0] != "" {
			return
		}
	}
	t.Fatalf("no off-CPU sample labelled pid=%s with a comm among %d samples", want, len(p.Sample))
}
