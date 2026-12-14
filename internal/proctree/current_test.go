package proctree

import (
	"encoding/binary"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func genRecs(recs ...Gen) []byte {
	b := make([]byte, 0, len(recs)*genRecSize)
	for _, g := range recs {
		var r [genRecSize]byte
		binary.NativeEndian.PutUint32(r[0:], g.TGID)
		binary.NativeEndian.PutUint64(r[8:], g.StartNS)
		b = append(b, r[:]...)
	}
	return b
}

func TestParseGenRecords(t *testing.T) {
	g := Gen{TGID: 7, StartNS: 100}
	got, ok, err := parseGenRecords(7, genRecs(g, g, g))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, g, got, "one record per thread coalesces")

	_, ok, err = parseGenRecords(7, nil)
	require.NoError(t, err)
	require.False(t, ok, "no records: the process is gone")

	_, _, err = parseGenRecords(7, genRecs(g)[:10])
	require.Error(t, err, "truncated")
	_, _, err = parseGenRecords(7, genRecs(Gen{TGID: 8, StartNS: 100}))
	require.Error(t, err, "another tgid")
	_, _, err = parseGenRecords(7, genRecs(g, Gen{TGID: 7, StartNS: 101}))
	require.Error(t, err, "contradictory starts")
}

func TestPidfdAliveTracksExit(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	fd, err := pidfdOpenForTest(cmd.Process.Pid)
	require.NoError(t, err)
	defer closeFD(fd)
	alive, err := pidfdAlive(fd)
	require.NoError(t, err)
	require.True(t, alive)
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	alive, err = pidfdAlive(fd)
	require.NoError(t, err)
	require.False(t, alive)

	_, err = pidfdAlive(-1)
	require.Error(t, err, "a bad descriptor is an error, never alive")
}

// [caps] The authoritative query: a followed child is current at its exact
// generation; after it exits, its number reports not followed; an unfollowed
// process reports not followed.
func TestCurrentReportsExactFollowedGeneration(t *testing.T) {
	requireTrackerCaps(t)
	self := uint32(os.Getpid())
	kt, err := loadKernelTree(self)
	require.NoError(t, err)
	t.Cleanup(func() { _ = kt.close() })
	require.NoError(t, kt.attachLifecycle())
	_, err = bootstrap(kt, self)
	require.NoError(t, err)

	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	child := uint32(cmd.Process.Pid)
	m, ok := followed(t, kt, int(child))
	require.True(t, ok)
	g, ok, err := kt.current(child)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, Gen{TGID: child, StartNS: m.StartNs}, g)

	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	_, ok, err = kt.current(child)
	require.NoError(t, err)
	require.False(t, ok)

	_, ok, err = kt.current(1) // init: alive, never followed here
	require.NoError(t, err)
	require.False(t, ok)
}

// The task iterator reads pid_fd == 0 as "no filter", so a pidfd that lands
// on descriptor 0 must move before it is used.
func TestNonZeroFDMovesDescriptorZero(t *testing.T) {
	saved, err := unix.Dup(0)
	require.NoError(t, err)
	defer func() { _ = unix.Dup2(saved, 0); _ = unix.Close(saved) }()
	require.NoError(t, unix.Close(0))
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	require.NoError(t, err)
	require.Equal(t, 0, fd, "the pidfd took the free slot 0")

	moved, err := nonZeroFD(fd)
	require.NoError(t, err)
	require.Positive(t, moved)
	defer func() { _ = unix.Close(moved) }()
	_, err = unix.FcntlInt(0, unix.F_GETFD, 0)
	require.Error(t, err, "descriptor 0 was released")

	same, err := nonZeroFD(moved)
	require.NoError(t, err)
	require.Equal(t, moved, same)
}

// [caps] The final poll is what binds the answer to a live process: a
// process that exits between the lookup and the poll is not followed.
func TestCurrentRejectsAProcessThatExitsMidQuery(t *testing.T) {
	requireTrackerCaps(t)
	self := uint32(os.Getpid())
	kt, err := loadKernelTree(self)
	require.NoError(t, err)
	t.Cleanup(func() { _ = kt.close() })
	require.NoError(t, kt.attachLifecycle())
	_, err = bootstrap(kt, self)
	require.NoError(t, err)

	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	child := uint32(cmd.Process.Pid)
	kt.beforeFinalPoll = func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	_, ok, err := kt.current(child)
	require.NoError(t, err)
	require.False(t, ok, "it was a member at the lookup but dead at the poll")
}
