package gpuprobe

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/proctree"
)

// sleeper is a real child process standing in for a running worker.
func sleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	require.NoError(t, cmd.Start())
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-waited })
	return cmd
}

// withQuotaSeams replaces the quota startup's system seams for one test.
func withQuotaSeams(t *testing.T, mapped func(pid uint32) (bool, error), open func(pid int) (int, error)) {
	t.Helper()
	oldProbe, oldMaps, oldOpen := quotaProbe, quotaMapsShim, quotaOpenPidfd
	quotaProbe = func() error { return nil }
	if mapped != nil {
		quotaMapsShim = func(pid uint32, _, _ uint64) (bool, error) { return mapped(pid) }
	}
	if open != nil {
		quotaOpenPidfd = open
	}
	t.Cleanup(func() { quotaProbe, quotaMapsShim, quotaOpenPidfd = oldProbe, oldMaps, oldOpen })
}

func quotaCfg(t *testing.T, follow FollowSource, ledger int) Config {
	t.Helper()
	return Config{
		ShimPath: selfExe(t),
		PID:      os.Getpid() + 1,
		Follow:   follow,
		Quota:    &QuotaConfig{Limit: gpuquota.Limit{Count: 4}, Ledger: ledger},
	}
}

func startTestQuota(t *testing.T, cfg Config) (*quotaState, error) {
	t.Helper()
	q, err := startQuota(cfg, testRegistry(t, newFakeRegistrar(), 8))
	if q != nil {
		t.Cleanup(func() { _ = q.close() })
	}
	return q, err
}

// bindable reports whether addr can be bound now, i.e. nobody holds it.
func bindable(t *testing.T, addr string) bool {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func shimAddrs(t *testing.T) (grant, enroll string) {
	t.Helper()
	dev, ino, err := enrollShimIdentity(selfExe(t))
	require.NoError(t, err)
	return grantAddressFor(dev, ino), enrollAddressFor(dev, ino)
}

func TestQuotaRefusesWhenGrantEndpointOwned(t *testing.T) {
	withQuotaSeams(t, func(uint32) (bool, error) { return false, nil }, nil)
	grantAddr, enrollAddr := shimAddrs(t)
	other, err := net.ListenUnix("unix", &net.UnixAddr{Name: grantAddr, Net: "unix"})
	require.NoError(t, err)
	defer func() { _ = other.Close() }()
	_, err = startTestQuota(t, quotaCfg(t, newGrantFollow(), 16))
	require.ErrorIs(t, err, ErrQuotaEndpointOwned)
	assert.Contains(t, err.Error(), "another collector owns the GPU grant or enroll endpoint for this shim")
	assert.True(t, bindable(t, enrollAddr), "the enroll endpoint was left bound")
}

func TestQuotaRefusesWhenEnrollEndpointOwned(t *testing.T) {
	withQuotaSeams(t, func(uint32) (bool, error) { return false, nil }, nil)
	grantAddr, enrollAddr := shimAddrs(t)
	other, err := net.ListenUnix("unix", &net.UnixAddr{Name: enrollAddr, Net: "unix"})
	require.NoError(t, err)
	defer func() { _ = other.Close() }()
	_, err = startTestQuota(t, quotaCfg(t, newGrantFollow(), 16))
	require.ErrorIs(t, err, ErrQuotaEndpointOwned)
	assert.True(t, bindable(t, grantAddr), "the grant listener was not closed")
}

func TestQuotaProbeFailureNamesOperation(t *testing.T) {
	withQuotaSeams(t, nil, nil)
	quotaProbe = func() error { return errors.New("SO_PEERPIDFD: protocol not available") }
	_, err := startTestQuota(t, quotaCfg(t, newGrantFollow(), 16))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--gpu-max-workers needs Linux 6.5 or newer")
	assert.Contains(t, err.Error(), "SO_PEERPIDFD")
}

func TestQuotaNeedsFollowMode(t *testing.T) {
	withQuotaSeams(t, nil, nil)
	cfg := quotaCfg(t, nil, 16)
	_, err := startTestQuota(t, cfg)
	require.Error(t, err)
}

func TestBootstrapChargesShimMappers(t *testing.T) {
	a, b := sleeper(t), sleeper(t)
	pa, pb := uint32(a.Process.Pid), uint32(b.Process.Pid) //nolint:gosec // pids fit
	withQuotaSeams(t, func(pid uint32) (bool, error) { return pid == pa, nil }, nil)
	f := newGrantFollow()
	f.follow(pa, 5)
	f.follow(pb, 6)
	q, err := startTestQuota(t, quotaCfg(t, f, 16))
	require.NoError(t, err)
	r := q.ledger.Snapshot(time.Now(), time.Minute)
	assert.Equal(t, 1, r.Charged)
	assert.EqualValues(t, 1, r.Unknown)
	assert.Zero(t, r.UnwatchedCharged, "a stable, live worker is watched")
	assert.False(t, q.cfiAllowedGen(proctree.Gen{TGID: pa, StartNS: 5}), "an unknown gets no GPU CFI until adopted")
	// Its death releases the charge.
	_ = a.Process.Kill()
	require.Eventually(t, func() bool {
		return q.ledger.Snapshot(time.Now(), time.Minute).Charged == 0
	}, 5*time.Second, 10*time.Millisecond)
}

// flakyFollow answers a different generation for pid from its n-th Current
// call on: the number changed hands during the bootstrap's validation.
type flakyFollow struct {
	grantFollow
	mu    sync.Mutex
	pid   uint32
	after int
	calls int
}

func (f *flakyFollow) Current(pid uint32) (proctree.Gen, bool, error) {
	g, ok, err := f.grantFollow.Current(pid)
	if pid != f.pid {
		return g, ok, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls > f.after {
		g.StartNS++
	}
	return g, ok, err
}

// The follow entry for the generation being accounted was replaced between
// the two reads: an entry is replaced only when its process died (exec
// keeps the generation), so the lifetime is released, not charged for life.
func TestBootstrapGenerationChangeIsDeath(t *testing.T) {
	a := sleeper(t)
	pa := uint32(a.Process.Pid) //nolint:gosec // a pid fits
	withQuotaSeams(t, func(uint32) (bool, error) { return true, nil }, nil)
	f := &flakyFollow{grantFollow: *newGrantFollow(), pid: pa, after: 1}
	f.follow(pa, 5)
	q, err := startTestQuota(t, quotaCfg(t, f, 16))
	require.NoError(t, err)
	r := q.ledger.Snapshot(time.Now(), time.Minute)
	assert.Zero(t, r.Charged)
	assert.EqualValues(t, 1, r.ReleasedDead)
	assert.Zero(t, q.watch.Len())
}

// A follow query that errors during validation cannot tell: the worker stays
// charged, unwatched.
func TestBootstrapValidationErrorLeavesUnwatched(t *testing.T) {
	a := sleeper(t)
	pa := uint32(a.Process.Pid) //nolint:gosec // a pid fits
	withQuotaSeams(t, func(uint32) (bool, error) { return true, nil }, nil)
	f := &exhaustingFollow{grantFollow: *newGrantFollow(), pid: pa, after: 1, err: unix.EIO}
	f.follow(pa, 5)
	q, err := startTestQuota(t, quotaCfg(t, f, 16))
	require.NoError(t, err)
	r := q.ledger.Snapshot(time.Now(), time.Minute)
	assert.Equal(t, 1, r.Charged)
	assert.Equal(t, 1, r.UnwatchedCharged)
}

func TestBootstrapUnreadableMapsChargesUnknown(t *testing.T) {
	a := sleeper(t)
	pa := uint32(a.Process.Pid) //nolint:gosec // a pid fits
	withQuotaSeams(t, func(uint32) (bool, error) { return false, os.ErrPermission }, nil)
	f := newGrantFollow()
	f.follow(pa, 5)
	q, err := startTestQuota(t, quotaCfg(t, f, 16))
	require.NoError(t, err)
	assert.Equal(t, 1, q.ledger.Snapshot(time.Now(), time.Minute).Charged,
		"a followed process that cannot be classified is charged, not skipped")
}

func TestBootstrapSkipsStaleGenerations(t *testing.T) {
	a := sleeper(t)
	pa := uint32(a.Process.Pid) //nolint:gosec // a pid fits
	withQuotaSeams(t, func(uint32) (bool, error) { return true, nil }, nil)
	// The map still holds an old generation the kernel no longer has as
	// current: Followed lists it, Current disagrees.
	f := &staleFollow{grantFollow: *newGrantFollow()}
	f.follow(pa, 5)
	q, err := startTestQuota(t, quotaCfg(t, f, 16))
	require.NoError(t, err)
	assert.Equal(t, 1, q.ledger.Snapshot(time.Now(), time.Minute).Charged, "only the current generation is charged")
}

type staleFollow struct{ grantFollow }

func (f *staleFollow) Followed() ([]proctree.Gen, error) {
	gens, err := f.grantFollow.Followed()
	for _, g := range gens {
		gens = append(gens, proctree.Gen{TGID: g.TGID, StartNS: g.StartNS - 1})
	}
	return gens, err
}

func TestBootstrapEMFILEFailsAndCleansUp(t *testing.T) {
	a := sleeper(t)
	pa := uint32(a.Process.Pid) //nolint:gosec // a pid fits
	withQuotaSeams(t, func(uint32) (bool, error) { return true, nil },
		func(int) (int, error) { return -1, unix.EMFILE })
	f := newGrantFollow()
	f.follow(pa, 5)
	_, err := startTestQuota(t, quotaCfg(t, f, 16))
	require.ErrorIs(t, err, unix.EMFILE)
	grantAddr, enrollAddr := shimAddrs(t)
	assert.True(t, bindable(t, grantAddr) && bindable(t, enrollAddr), "endpoints left bound after a failed startup")
}

func TestBootstrapLargerThanLedgerFailsAndCleansUp(t *testing.T) {
	a, b := sleeper(t), sleeper(t)
	withQuotaSeams(t, func(uint32) (bool, error) { return true, nil }, nil)
	f := newGrantFollow()
	f.follow(uint32(a.Process.Pid), 5) //nolint:gosec // pids fit
	f.follow(uint32(b.Process.Pid), 6) //nolint:gosec // pids fit
	before := openPidfds(t)
	_, err := startTestQuota(t, quotaCfg(t, f, 1))
	require.ErrorIs(t, err, gpuquota.ErrLedgerFull)
	assert.True(t, strings.Contains(err.Error(), "--gpu-max-workers-ledger"), err.Error())
	grantAddr, enrollAddr := shimAddrs(t)
	assert.True(t, bindable(t, grantAddr) && bindable(t, enrollAddr))
	assert.Equal(t, before, openPidfds(t), "pidfds leaked on a failed startup")
}

func TestQuotaServesOnlyAfterStart(t *testing.T) {
	withQuotaSeams(t, func(uint32) (bool, error) { return false, nil }, nil)
	q, err := startTestQuota(t, quotaCfg(t, &followAll{}, 16))
	require.NoError(t, err)
	grantAddr, _ := shimAddrs(t)
	c := startGrantClient(t, "ask", grantAddr)
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, q.ledger.Snapshot(time.Now(), time.Minute).Live, "a request was decided before the barrier lifted")
	q.start()
	assert.Equal(t, "G", c.reply(t))
}

// A granted stub with a 3 s launch period still checks its health at least
// once a second, so a collector that replaced another between two launches
// gets a snapshot within the refresh window rather than at the next launch.
func TestGrantedStubChecksHealthAtLeastEverySecond(t *testing.T) {
	stub := buildStub(t)
	dev, ino, err := enrollShimIdentity(stub)
	require.NoError(t, err)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: grantAddressFor(dev, ino), Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			buf := make([]byte, 8)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte{'G'})
			_ = c.Close()
		}
	}()

	cmd := exec.Command(stub, "2", "3000000", "8", "0")
	cmd.Env = append(os.Environ(), "PERFAGENT_GPU_ACTIVATION=grant", "PERFAGENT_GPU_ENROLL_TIMEOUT_MS=500")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "grant=granted")
	m := regexp.MustCompile(`health_checks=(\d+)`).FindSubmatch(out)
	require.NotNil(t, m, "%s", out)
	n, err := strconv.Atoi(string(m[1]))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 6, "about 6 s of run must see at least 6 health checks; got %d", n)
}

// exhaustingFollow fails pid's n-th Current call onwards with err, the way
// the real query fails when the bootstrap's own pidfd took the last free
// descriptor.
type exhaustingFollow struct {
	grantFollow
	mu    sync.Mutex
	pid   uint32
	after int
	calls int
	err   error
}

func (f *exhaustingFollow) Current(pid uint32) (proctree.Gen, bool, error) {
	g, ok, err := f.grantFollow.Current(pid)
	if pid != f.pid {
		return g, ok, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls > f.after {
		return proctree.Gen{}, false, fmt.Errorf("open task iterator: %w", f.err)
	}
	return g, ok, err
}

func TestBootstrapDescriptorExhaustionInValidationFailsAndCleansUp(t *testing.T) {
	for _, errno := range []error{unix.EMFILE, unix.ENFILE} {
		t.Run(errno.Error(), func(t *testing.T) {
			a := sleeper(t)
			pa := uint32(a.Process.Pid) //nolint:gosec // a pid fits
			withQuotaSeams(t, func(uint32) (bool, error) { return true, nil }, nil)
			f := &exhaustingFollow{grantFollow: *newGrantFollow(), pid: pa, after: 1, err: errno}
			f.follow(pa, 5)
			before := openPidfds(t)
			_, err := startTestQuota(t, quotaCfg(t, f, 16))
			require.ErrorIs(t, err, errno)
			grantAddr, enrollAddr := shimAddrs(t)
			assert.True(t, bindable(t, grantAddr) && bindable(t, enrollAddr), "endpoints left bound")
			assert.Equal(t, before, openPidfds(t), "the bootstrap pidfd leaked")
		})
	}
}

func TestBootstrapDescriptorExhaustionInMapsFails(t *testing.T) {
	a := sleeper(t)
	pa := uint32(a.Process.Pid) //nolint:gosec // a pid fits
	withQuotaSeams(t, func(uint32) (bool, error) { return false, fmt.Errorf("open maps: %w", unix.EMFILE) }, nil)
	f := newGrantFollow()
	f.follow(pa, 5)
	_, err := startTestQuota(t, quotaCfg(t, f, 16))
	require.ErrorIs(t, err, unix.EMFILE)
}

// Close stops both endpoints and the watcher first and only then takes the
// final report, so nothing can change it afterwards.
func TestQuotaFinalReportIsTakenAfterTheSourcesStop(t *testing.T) {
	withQuotaSeams(t, func(uint32) (bool, error) { return false, nil }, nil)
	q, err := startTestQuota(t, quotaCfg(t, &followAll{}, 16))
	require.NoError(t, err)
	require.Nil(t, q.final(), "a final report before close")
	q.start()
	grantAddr, _ := shimAddrs(t)
	c := startGrantClient(t, "ask", grantAddr)
	require.Equal(t, "G", c.reply(t))
	require.NoError(t, q.close())
	f := q.final()
	require.NotNil(t, f)
	assert.EqualValues(t, 1, f.Granted)
	// The worker dies after close: nothing is watching, and the final
	// report does not move.
	c.stop()
	time.Sleep(200 * time.Millisecond)
	assert.EqualValues(t, 0, q.final().ReleasedDead)
	assert.Equal(t, 1, q.final().Charged)
}

// Requests the agent could not bind to a followed lifetime are dropped with
// no reply; the report says how many and why, so an operator who pointed
// --pid at the wrong root sees it.
func TestQuotaReportShowsDroppedRequests(t *testing.T) {
	withQuotaSeams(t, func(uint32) (bool, error) { return false, nil }, nil)
	q, err := startTestQuota(t, quotaCfg(t, newGrantFollow(), 16)) // nothing followed
	require.NoError(t, err)
	q.start()
	grantAddr, _ := shimAddrs(t)
	require.Equal(t, "EOF", startGrantClient(t, "ask", grantAddr).reply(t))
	require.Eventually(t, func() bool { return q.report().GrantDropped == 1 }, 5*time.Second, 10*time.Millisecond)
	lines := strings.Join(q.report().Lines(), "\n")
	assert.Contains(t, lines, "gpu_grant: requests=0 dropped=1 malformed=0 accept_retries=0 denied_unbound=0 watch_errors=0 last_error=")
	assert.Contains(t, lines, "is not followed")
}

// A worker that died while the bootstrap was accounting for it is not
// charged: its pidfd reads exited for the generation just validated, or the
// number has no process at all. Charging it would hold a slot for the
// agent's whole life.
func TestBootstrapWorkerDeadDuringAccountingIsNotCharged(t *testing.T) {
	t.Run("zombie", func(t *testing.T) {
		cmd := exec.Command("sleep", "60")
		require.NoError(t, cmd.Start())
		pz := uint32(cmd.Process.Pid) //nolint:gosec // a pid fits
		require.NoError(t, cmd.Process.Kill())
		// Dead but not yet reaped: pidfd_open works and reads exited.
		require.Eventually(t, func() bool {
			b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pz))
			return strings.Contains(string(b), ") Z ")
		}, 5*time.Second, 10*time.Millisecond)
		t.Cleanup(func() { _ = cmd.Wait() })
		withQuotaSeams(t, func(uint32) (bool, error) { return true, nil }, nil)
		f := newGrantFollow()
		f.follow(pz, 5)
		q, err := startTestQuota(t, quotaCfg(t, f, 16))
		require.NoError(t, err)
		r := q.report()
		assert.Zero(t, r.Charged, "a dead worker holds a slot")
		assert.EqualValues(t, 1, r.ReleasedDead)
	})
	t.Run("gone", func(t *testing.T) {
		withQuotaSeams(t, func(uint32) (bool, error) { return true, nil },
			func(int) (int, error) { return -1, unix.ESRCH })
		f := newGrantFollow()
		f.follow(424242, 5)
		q, err := startTestQuota(t, quotaCfg(t, f, 16))
		require.NoError(t, err)
		assert.Zero(t, q.report().Charged, "a worker with no process holds a slot")
	})
}
