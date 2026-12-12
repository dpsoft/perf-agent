package proctree

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/require"
)

func TestFollowedMapSpecShape(t *testing.T) {
	spec, err := FollowedMapSpec()
	require.NoError(t, err)
	require.Equal(t, ebpf.Hash, spec.Type)
	require.EqualValues(t, 4, spec.KeySize)
	require.EqualValues(t, 16, spec.ValueSize)
	require.EqualValues(t, 1024, spec.MaxEntries)
}

func TestTrackerLoads(t *testing.T) {
	requireTrackerCaps(t)
	kt, err := loadKernelTree(uint32(os.Getpid()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = kt.close() })
	require.NoError(t, kt.attachLifecycle())
}

// clkTck is the USER_HZ that /proc/<pid>/stat field 22 counts in. It is 100
// on every architecture Linux supports for userspace ABI purposes.
const clkTck = 100

func procStartTicks(t *testing.T, pid int) uint64 {
	t.Helper()
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	require.NoError(t, err)
	// comm can hold spaces and parentheses: split after the last ')'.
	rest := string(b[strings.LastIndexByte(string(b), ')')+2:])
	fields := strings.Fields(rest)
	// field 22 overall is index 19 after pid and comm.
	v, err := strconv.ParseUint(fields[19], 10, 64)
	require.NoError(t, err)
	return v
}

func TestForkInsertsChildBeforeItRuns(t *testing.T) {
	requireTrackerCaps(t)
	self := uint32(os.Getpid())
	kt, err := loadKernelTree(self)
	require.NoError(t, err)
	t.Cleanup(func() { _ = kt.close() })
	require.NoError(t, kt.attachLifecycle())
	require.NoError(t, kt.runPass())

	g, ok, err := kt.rootGen()
	require.NoError(t, err)
	require.True(t, ok, "the first pass seeds the root")
	require.Equal(t, self, g.TGID)

	cmd := exec.Command("/bin/sleep", "1")
	require.NoError(t, cmd.Start())
	child := uint32(cmd.Process.Pid)

	v, found, err := kt.lookup(child)
	require.NoError(t, err)
	require.True(t, found, "the child is a member from fork")
	require.Equal(t, self, v.CreatorTgid)
	// Start returns once exec closes the CLOEXEC status pipe, which happens
	// before the sched_process_exec tracepoint, so the bump can trail it.
	require.Eventually(t, func() bool {
		v, _, err = kt.lookup(child)
		return err == nil && v.ExecRev == 1
	}, 5*time.Second, 10*time.Millisecond, "fork inserted 0, the exec bumped it")

	// Multiply before dividing: start_ns is about 1e15 here, so the product
	// stays far below 2^64, and no precision is lost to an early division.
	got := v.StartNs * clkTck / 1_000_000_000
	want := procStartTicks(t, int(child))
	require.InDelta(t, float64(want), float64(got), 1)

	require.NoError(t, cmd.Wait())
	_, found, err = kt.lookup(child)
	require.NoError(t, err)
	require.False(t, found, "group death removes the entry")
	st, err := kt.stats()
	require.NoError(t, err)
	require.GreaterOrEqual(t, st.ExitDeleted, uint64(1))
}
