package gpuprobe_test

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dpsoft/perf-agent/gpu"
	"github.com/dpsoft/perf-agent/gpuprobe"
	"github.com/dpsoft/perf-agent/internal/proctree"
)

// followStub runs the stub as the followed root: a shell that waits for one
// line, then execs the stub, so the stub starts after the consumer attached.
type followStub struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
}

func startFollowedRoot(t *testing.T, stub string) *followStub {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf("read go; exec %s 500 1000 8 10000", stub))
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return &followStub{cmd: cmd, stdin: in}
}

func attachFollowing(t *testing.T, stub string, root int) (*gpuprobe.Consumer, *proctree.Tracker) {
	t.Helper()
	tr, err := proctree.Start(proctree.Config{RootTGID: uint32(root)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })
	c, err := gpuprobe.Attach(gpuprobe.Config{
		ShimPath: stub,
		PID:      root,
		Backend:  gpu.GPUBackendID("stub"),
		Sink:     gpu.NewTimeline(gpu.TimelineConfig{}),
		Follow:   tr,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()
	// Run must have returned before Close: its shutdown still uses the reader.
	t.Cleanup(func() { cancel(); <-done; _ = c.Close() })
	tr.Run()
	return c, tr
}

func runUnfollowedStub(t *testing.T, stub string) io.WriteCloser {
	t.Helper()
	b := exec.Command(stub, "500", "1000", "8", "10000")
	in, err := b.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, b.Start())
	t.Cleanup(func() { _ = in.Close(); _ = b.Process.Kill(); _ = b.Wait() })
	return in
}

// One PID-0 link on the shim inode: the followed stub's batches arrive and
// the unrelated stub's, on the same inode, are refused in the program.
func TestFollowAttachAdmitsOnlyFollowedPIDs(t *testing.T) {
	if !hasBPFAndPerfmon() {
		t.Skip("needs CAP_BPF and CAP_PERFMON")
	}
	built := filepath.Join("..", "shim", "perfagent-gpu-stub")
	requireBuilt(t, built)
	stub := privateStubCopy(t, built)

	root := startFollowedRoot(t, stub)
	c, _ := attachFollowing(t, stub, root.cmd.Process.Pid)
	_, err := root.stdin.Write([]byte("go\n")) // the followed root becomes stub A
	require.NoError(t, err)
	runUnfollowedStub(t, stub) // stub B: same inode, not followed

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		st := c.Stats()
		if st.Batches > 0 && st.NotFollowed > 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	st := c.Stats()
	t.Fatalf("Batches %d, NotFollowed %d: want the followed stub's batches and the other stub's refused", st.Batches, st.NotFollowed)
}

// The refusal is counted where the program returns early: an unfollowed
// stub alone produces no batch at all, only NotFollowed.
func TestNotFollowedCountsAtTheEarlyReturn(t *testing.T) {
	if !hasBPFAndPerfmon() {
		t.Skip("needs CAP_BPF and CAP_PERFMON")
	}
	built := filepath.Join("..", "shim", "perfagent-gpu-stub")
	requireBuilt(t, built)
	stub := privateStubCopy(t, built)

	root := exec.Command("/bin/sleep", "30") // a followed root that never runs the shim
	require.NoError(t, root.Start())
	t.Cleanup(func() { _ = root.Process.Kill(); _ = root.Wait() })
	c, _ := attachFollowing(t, stub, root.Process.Pid)
	runUnfollowedStub(t, stub)

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if c.Stats().NotFollowed > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	st := c.Stats()
	require.Positive(t, st.NotFollowed, "the unfollowed stub's batches were not counted")
	require.Zero(t, st.Batches, "a batch from an unfollowed process got past the early return")
}
