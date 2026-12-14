package gpuprobe

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/dpsoft/perf-agent/internal/gpuabi"
	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/proctree"
)

// keyAtGen1 resolves every pid to generation 1, the generation the fake
// follow sources report.
func keyAtGen1(pid uint32) (gpuquota.Key, bool) {
	return gpuquota.Key{TGID: pid, StartNS: 1}, true
}

func quotaFollower(t *testing.T, f *fakeRegistrar, allowed func(proctree.Gen) bool) (*gpuFollower, *pidRegistry) {
	t.Helper()
	r := testRegistry(t, f, 8)
	owners := proctree.NewOwners(func(pid uint32) (proctree.Gen, bool, error) {
		return proctree.Gen{TGID: pid, StartNS: 1}, true, nil
	})
	r.setOwners(owners, func() {})
	g := &gpuFollower{owners: owners, registry: r, mapsShim: func(uint32) bool { return true }, cfiAllowed: allowed}
	return g, r
}

func TestQuotaFollowerSkipsCFIForDormantWorker(t *testing.T) {
	f := newFakeRegistrar()
	g, _ := quotaFollower(t, f, func(proctree.Gen) bool { return false })
	require.NoError(t, g.Added(proctree.Member{Gen: proctree.Gen{TGID: 41, StartNS: 1}}))
	require.NoError(t, g.Exec(proctree.Member{Gen: proctree.Gen{TGID: 41, StartNS: 1}}))
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, f.registeredPIDs(), "a dormant worker got GPU CFI")
}

func TestQuotaFollowerRegistersGrantedWorker(t *testing.T) {
	f := newFakeRegistrar()
	g, r := quotaFollower(t, f, func(gen proctree.Gen) bool { return gen.TGID == 42 })
	require.NoError(t, g.Added(proctree.Member{Gen: proctree.Gen{TGID: 42, StartNS: 1}}))
	eventuallyReady(t, r, 42)
	assert.Equal(t, []uint32{42}, f.registeredPIDs())
}

func TestNoQuotaFollowerUnchanged(t *testing.T) {
	f := newFakeRegistrar()
	g, r := quotaFollower(t, f, nil)
	require.NoError(t, g.Added(proctree.Member{Gen: proctree.Gen{TGID: 43, StartNS: 1}}))
	eventuallyReady(t, r, 43)
	assert.Equal(t, []uint32{43}, f.registeredPIDs())
}

// quotaEnroll is an enroll listener in quota mode whose only peer is this
// test process.
func quotaEnroll(t *testing.T, ledger *gpuquota.Ledger) (*enrollListener, string) {
	t.Helper()
	shim := selfExe(t)
	r := testRegistry(t, newFakeRegistrar(), 8)
	l, err := buildEnrollListener(Config{ShimPath: shim, PID: os.Getpid() + 1, Follow: newFakeFollow(uint32(os.Getpid()))}, r)
	require.NoError(t, err)
	l.quota, l.follow = ledger, newFakeFollow(uint32(os.Getpid()))
	l.start()
	t.Cleanup(func() { _ = l.close() })
	return l, shim
}

func TestEnrollNoncompliantServedAndCounted(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	l, shim := quotaEnroll(t, ledger)
	assert.Equal(t, byte(enrollReplyOK), dialEnroll(t, shim), "a noncompliant client is served as today")
	assert.EqualValues(t, 1, l.snapshot().noncompliant)
	s := ledger.Snapshot(time.Now(), time.Minute)
	assert.EqualValues(t, 1, s.Noncompliant)
	assert.Zero(t, s.Live, "a noncompliant client never becomes a candidate")
	assert.True(t, ledger.CFIAllowed(gpuquota.Key{TGID: uint32(os.Getpid()), StartNS: 1}))
}

func TestEnrollAdoptsUnknown(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	self := gpuquota.Key{TGID: uint32(os.Getpid()), StartNS: 1}
	require.NoError(t, ledger.Bootstrap(self, true))
	require.False(t, ledger.CFIAllowed(self))
	l, shim := quotaEnroll(t, ledger)
	assert.Equal(t, byte(enrollReplyOK), dialEnroll(t, shim))
	assert.EqualValues(t, 1, l.snapshot().adopted)
	assert.True(t, ledger.CFIAllowed(self), "an authenticated enroll adopts the unknown")
	assert.Equal(t, 1, ledger.Snapshot(time.Now(), time.Minute).Charged, "adoption keeps the one charge")
}

func TestForkedChildOfGrantedWorkerIsNotChargedAtEnroll(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 1}, 16)
	parent := gpuquota.Key{TGID: uint32(os.Getpid()) + 1000, StartNS: 1}
	require.Equal(t, gpuquota.StepReserved, ledger.Begin(parent).Kind)
	require.Equal(t, byte('G'), ledger.Attach(parent, true).Reply)
	_, shim := quotaEnroll(t, ledger)
	// This process plays the child: it inherited CUPTI state, never asked.
	assert.Equal(t, byte(enrollReplyOK), dialEnroll(t, shim))
	s := ledger.Snapshot(time.Now(), time.Minute)
	assert.Equal(t, 1, s.Charged)
	assert.Equal(t, 1, s.Live)
	assert.EqualValues(t, 1, s.Noncompliant)
}

// quotaConsumer is a consumer in quota mode with a fake registrar.
func quotaConsumer(t *testing.T, ledger *gpuquota.Ledger) (*Consumer, *fakeRegistrar) {
	t.Helper()
	c, _, _ := stackConsumer(t, &recordingSink{}, Config{})
	f := newFakeRegistrar()
	c.unwind = testRegistry(t, f, 8)
	if ledger != nil {
		c.quota = &quotaHooks{ledger: ledger, keyOf: keyAtGen1}
	}
	return c, f
}

func nameBatchFrom(pid uint32) []byte {
	b := kernelNameBatch(0xAB, "k", false)
	putU32(b[16:], pid)
	return b
}

func TestUnadoptedUnknownFirstBatchQueuesNoCFI(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	k := gpuquota.Key{TGID: 777, StartNS: 1}
	require.NoError(t, ledger.Bootstrap(k, true))
	c, f := quotaConsumer(t, ledger)

	apply(t, c, launchBatchWith(777, 1))
	apply(t, c, nameBatchFrom(777))
	apply(t, c, execBatchWith(777, 0, 2)) // start 0: zero-time
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, f.registeredPIDs(), "an unadopted unknown got GPU CFI from its first batches")
	_, _, tracked := entryOf(c.unwind, 777)
	assert.False(t, tracked, "the registry queued work for an unadopted unknown")

	apply(t, c, execBatchWith(777, 1000, 3)) // a valid execution adopts it
	eventuallyReady(t, c.unwind, 777)
	apply(t, c, launchBatchWith(777, 4))
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, []uint32{777}, f.registeredPIDs(), "registered exactly once after adoption")
	assert.True(t, ledger.CFIAllowed(k))
}

func TestValidExecAdoptsUnknownAndInstallsCFI(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	require.NoError(t, ledger.Bootstrap(gpuquota.Key{TGID: 778, StartNS: 1}, true))
	c, f := quotaConsumer(t, ledger)
	apply(t, c, execBatchWith(778, 1000, 1))
	eventuallyReady(t, c.unwind, 778)
	assert.Equal(t, []uint32{778}, f.registeredPIDs())
}

func TestQuotaDormantWorkerBatchesQueueNoCFI(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	c, f := quotaConsumer(t, ledger)
	apply(t, c, launchBatchWith(779, 1)) // no record at all
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, f.registeredPIDs())
}

func TestNoQuotaFirstBatchStillRegisters(t *testing.T) {
	c, f := quotaConsumer(t, nil)
	apply(t, c, nameBatchFrom(780))
	eventuallyReady(t, c.unwind, 780)
	assert.Equal(t, []uint32{780}, f.registeredPIDs())
}

func TestZeroTimeExecsCountedPerLifetimeFromBatches(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	k := gpuquota.Key{TGID: 781, StartNS: 1}
	require.Equal(t, gpuquota.StepReserved, ledger.Begin(k).Kind)
	require.Equal(t, byte('G'), ledger.Attach(k, true).Reply)
	c, _ := quotaConsumer(t, ledger)
	apply(t, c, launchBatchWith(781, 1, 2))
	apply(t, c, execBatchWith(781, 0, 3))    // start 0
	apply(t, c, execBatchWith(781, 5000, 4)) // valid
	launches, valid, zero, ok := ledger.Counters(k)
	require.True(t, ok)
	assert.EqualValues(t, 1, launches, "one launch batch")
	assert.EqualValues(t, 1, valid)
	assert.EqualValues(t, 1, zero)
}

func healthBatch(pid uint32, h gpuabi.Health) []byte {
	buf := make([]byte, batchHdrSize+gpuabi.SizeHealth)
	putU32(buf[0:], kindHealth)
	putU32(buf[4:], 1)
	putU32(buf[16:], pid)
	putU64(buf[24:], uint64(gpuabi.SizeHealth))
	putU32(buf[32:], ^uint32(0))
	rec := buf[batchHdrSize:]
	putU64(rec[0:], h.EnableFailed)
	putU64(rec[8:], h.Enabled)
	putU64(rec[16:], h.Execs)
	putU64(rec[24:], h.ZeroTimeExecs)
	return buf
}

func TestKindHealthBelowKindMax(t *testing.T) {
	require.Less(t, kindHealth, kindMax)
	require.Equal(t, uint64(kindHealth), cookieFor("gpu_health_v1"))
}

func TestHealthBatchDecodes(t *testing.T) {
	b, err := decodeBatch(healthBatch(5, gpuabi.Health{EnableFailed: 1, Enabled: 2, Execs: 3, ZeroTimeExecs: 4}))
	require.NoError(t, err)
	require.Equal(t, []gpuabi.Health{{EnableFailed: 1, Enabled: 2, Execs: 3, ZeroTimeExecs: 4}}, b.Healths)
}

func TestNoQuotaHealthCountedNotLedgered(t *testing.T) {
	c, _ := quotaConsumer(t, nil)
	apply(t, c, healthBatch(790, gpuabi.Health{EnableFailed: 1}))
	assert.EqualValues(t, 1, c.Stats().HealthRecords)
}

func TestQuotaHealthReachesTheLedger(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	k := gpuquota.Key{TGID: 791, StartNS: 1}
	require.Equal(t, gpuquota.StepReserved, ledger.Begin(k).Kind)
	require.Equal(t, byte('G'), ledger.Attach(k, true).Reply)
	c, _ := quotaConsumer(t, ledger)
	apply(t, c, healthBatch(791, gpuabi.Health{EnableFailed: 1, Enabled: 0, Execs: 0}))
	r := ledger.Snapshot(time.Now(), time.Minute)
	require.Len(t, r.Lifetimes, 1)
	assert.EqualValues(t, 1, r.Lifetimes[0].EnableFailed)
	assert.EqualValues(t, 1, c.Stats().HealthRecords)
}

// The quota check passed for G1, then the number became G2 before the
// registry captured its owner: G2 must get no CFI on G1's authorization.
func TestNoteGenRefusesAnotherGeneration(t *testing.T) {
	r, reg, k, _ := followRegistry(t, 0)
	const pid = 9
	k.set(proctree.Gen{TGID: pid, StartNS: 2}) // the kernel already says G2
	require.False(t, r.noteGen(pid, proctree.Gen{TGID: pid, StartNS: 1}))
	time.Sleep(50 * time.Millisecond)
	_, _, ok := entryOf(r, pid)
	require.False(t, ok, "an entry was created for a generation that was not authorized")
	reg.mu.Lock()
	defer reg.mu.Unlock()
	require.Empty(t, reg.installs[pid])
}

func TestNoteGenRegistersTheAuthorizedGeneration(t *testing.T) {
	r, _, k, _ := followRegistry(t, 0)
	const pid = 10
	k.set(proctree.Gen{TGID: pid, StartNS: 1})
	r.noteGen(pid, proctree.Gen{TGID: pid, StartNS: 1})
	eventuallyReady(t, r, pid)
}

func TestQuotaBatchForAReplacedGenerationQueuesNoCFI(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	g1 := gpuquota.Key{TGID: 792, StartNS: 1}
	require.Equal(t, gpuquota.StepReserved, ledger.Begin(g1).Kind)
	require.Equal(t, byte('G'), ledger.Attach(g1, true).Reply)
	c, _, _ := stackConsumer(t, &recordingSink{}, Config{})
	r, reg, k, _ := followRegistry(t, 8)
	c.unwind = r
	// keyOf answers G1 (the batch's authorization); the registry's owner
	// query, a moment later, answers G2.
	c.quota = &quotaHooks{ledger: ledger, keyOf: keyAtGen1}
	k.set(proctree.Gen{TGID: 792, StartNS: 2})
	apply(t, c, launchBatchWith(792, 1))
	time.Sleep(50 * time.Millisecond)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	require.Empty(t, reg.installs[792], "G2 got CFI on G1's grant")
}

func TestQuotaFollowerPassesTheMemberGeneration(t *testing.T) {
	r, reg, k, owners := followRegistry(t, 8)
	var asked []proctree.Gen
	g := &gpuFollower{owners: owners, registry: r, mapsShim: func(uint32) bool { return true },
		cfiAllowed: func(gen proctree.Gen) bool { asked = append(asked, gen); return true }}
	k.set(proctree.Gen{TGID: 11, StartNS: 7})
	require.NoError(t, g.Added(proctree.Member{Gen: proctree.Gen{TGID: 11, StartNS: 7}}))
	require.Equal(t, []proctree.Gen{{TGID: 11, StartNS: 7}}, asked, "eligibility is judged for the member's own generation")
	eventuallyReady(t, r, 11)
	_ = reg
}

// quotaEnrollFollow is an enroll listener in quota mode bound through the
// peer pidfd and follow, not started.
func quotaEnrollFollow(t *testing.T, ledger *gpuquota.Ledger, follow FollowSource) (*enrollListener, *fakeRegistrar) {
	t.Helper()
	shim := selfExe(t)
	f := newFakeRegistrar()
	r := testRegistry(t, f, 8)
	l, err := buildEnrollListener(Config{ShimPath: shim, PID: os.Getpid() + 1, Follow: &followAll{}}, r)
	require.NoError(t, err)
	l.quota, l.follow = ledger, follow
	t.Cleanup(func() { _ = l.close() })
	return l, f
}

func TestQuotaEnrollKeyFailureRegistersNothing(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	self := gpuquota.Key{TGID: uint32(os.Getpid()), StartNS: 1}
	require.NoError(t, ledger.Bootstrap(self, true))
	l, f := quotaEnrollFollow(t, ledger, newGrantFollow()) // nothing followed
	l.start()
	assert.Equal(t, byte(enrollReplyRefused), dialEnroll(t, selfExe(t)))
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, f.registeredPIDs(), "a quota enroll without a bound lifetime did registry work")
	assert.False(t, ledger.CFIAllowed(self), "the unknown was adopted without a bound lifetime")
}

func TestQuotaEnrollExitedPeerDoesNotAdoptTheReplacement(t *testing.T) {
	ledger := gpuquota.New(gpuquota.Limit{Count: 4}, 16)
	follow := newGrantFollow()
	l, f := quotaEnrollFollow(t, ledger, follow)
	c := startGrantClient(t, "enrollexit", l.address())
	require.NoError(t, c.cmd.Wait()) // connected, then exited and reaped
	// The number now names a replacement lifetime, which is an unadopted
	// unknown in the ledger and maps the shim (a /proc fixture, so the maps
	// check passes and only the pidfd binding stands between the dead
	// peer's request and the replacement).
	follow.follow(c.pid(), 2)
	proc := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(proc, strconv.Itoa(int(c.pid()))), 0o755))
	line := fmt.Sprintf("7f0000000000-7f0000001000 r-xp 00000000 %x:%x %d /shim\n",
		unix.Major(l.dev), unix.Minor(l.dev), l.ino)
	require.NoError(t, os.WriteFile(filepath.Join(proc, strconv.Itoa(int(c.pid())), "maps"), []byte(line), 0o644))
	l.procRoot = proc
	repl := gpuquota.Key{TGID: c.pid(), StartNS: 2}
	require.NoError(t, ledger.Bootstrap(repl, true))
	l.start()
	require.Eventually(t, func() bool { return l.snapshot().refused >= 1 }, 5*time.Second, 10*time.Millisecond)
	assert.False(t, ledger.CFIAllowed(repl), "the replacement was adopted by a dead peer's enroll")
	assert.Empty(t, f.registeredPIDs())
}
