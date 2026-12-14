package gpuprobe_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dpsoft/perf-agent/gpu"
	"github.com/dpsoft/perf-agent/gpuprobe"
	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/proctree"
)

// lockedBuffer collects a child's stderr while the test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Quota mode end to end in one process tree: two grant-mode stubs start
// under a followed root after the consumer attached, with a cap of one.
// Exactly one is granted, the other stays dormant, and the granted one's
// health record reaches the ledger through the quota-only probe.
func TestQuotaAttachGrantsOneOfTwoStubs(t *testing.T) {
	if !hasBPFAndPerfmon() {
		t.Skip("needs CAP_BPF and CAP_PERFMON")
	}
	built := filepath.Join("..", "shim", "perfagent-gpu-stub")
	requireBuilt(t, built)
	stub := privateStubCopy(t, built)

	var stderr lockedBuffer
	script := fmt.Sprintf("read go; for i in 1 2; do PERFAGENT_GPU_ACTIVATION=grant %s 200 1000 8 6000 & done; wait", stub)
	root := exec.Command("/bin/sh", "-c", script)
	root.Stderr = &stderr
	in, err := root.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, root.Start())
	t.Cleanup(func() { _ = in.Close(); _ = root.Process.Kill(); _ = root.Wait() })

	tr, err := proctree.Start(proctree.Config{RootTGID: uint32(root.Process.Pid)}) //nolint:gosec // a pid fits
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	c, err := gpuprobe.Attach(gpuprobe.Config{
		ShimPath: stub,
		PID:      root.Process.Pid,
		Backend:  gpu.GPUBackendID("stub"),
		Sink:     gpu.NewTimeline(gpu.TimelineConfig{}),
		Follow:   tr,
		Quota:    &gpuprobe.QuotaConfig{Limit: gpuquota.Limit{Count: 1}},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done; _ = c.Close() })
	tr.Run()

	_, err = in.Write([]byte("go\n"))
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		q := c.Stats().Quota
		return q != nil && q.Granted+q.Denied == 2
	}, 15*time.Second, 100*time.Millisecond, "both stubs' requests were not decided; stderr:\n%s", stderr.String())
	q := c.Stats().Quota
	assert.EqualValues(t, 1, q.Granted)
	assert.EqualValues(t, 1, q.Denied)
	assert.Equal(t, 1, q.Charged)
	assert.Equal(t, 1, strings.Count(stderr.String(), "grant=granted"), stderr.String())
	assert.Equal(t, 1, strings.Count(stderr.String(), "grant=denied"), stderr.String())
	require.Eventually(t, func() bool { return c.Stats().HealthRecords > 0 }, 10*time.Second, 100*time.Millisecond,
		"the granted stub's health record did not arrive")
}
