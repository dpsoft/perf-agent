package proctree

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// recorder is a Subscriber that logs every callback in order. onRemoved runs
// inside Removed, to model a consumer that is slow while it tears down.
type recorder struct {
	signal    Signal
	log       []string
	fail      bool
	onRemoved func()
}

func (r *recorder) Added(m Member) error {
	r.log = append(r.log, fmt.Sprintf("added %d@%d", m.TGID, m.StartNS))
	return r.err()
}

func (r *recorder) Exec(m Member) error {
	r.log = append(r.log, fmt.Sprintf("exec %d@%d rev=%d", m.TGID, m.StartNS, m.ExecRev))
	return r.err()
}

func (r *recorder) Removed(g Gen) error {
	if r.onRemoved != nil {
		r.onRemoved()
	}
	r.log = append(r.log, fmt.Sprintf("removed %d@%d", g.TGID, g.StartNS))
	return r.err()
}

func (r *recorder) Signal() Signal { return r.signal }

func (r *recorder) err() error {
	if r.fail {
		return errors.New("subscriber failed")
	}
	return nil
}

func (r *recorder) count(prefix string) int {
	n := 0
	for _, l := range r.log {
		if len(l) >= len(prefix) && l[:len(prefix)] == prefix {
			n++
		}
	}
	return n
}

func newTestMirror() (*mirror, *fakeClock, *recorder) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	rec := &recorder{signal: SignalCFI}
	return newMirror(clk.now, []Subscriber{rec}), clk, rec
}

func fork(tgid uint32, start uint64) event {
	return event{kind: evFork, gen: Gen{TGID: tgid, StartNS: start}, creator: 1, comm: "w"}
}

func execEv(tgid uint32, start uint64, rev uint32) event {
	return event{kind: evExec, gen: Gen{TGID: tgid, StartNS: start}, execRev: rev, comm: "w"}
}

func exit(tgid uint32, start uint64) event {
	return event{kind: evExit, gen: Gen{TGID: tgid, StartNS: start}}
}

func overflowEv(tgid uint32, start uint64) event {
	return event{kind: evOverflow, gen: Gen{TGID: tgid, StartNS: start}, comm: "big"}
}

func confirmAll() func(Gen) (bool, error) {
	return func(Gen) (bool, error) { return true, nil }
}

func never(Gen) (bool, error) { return false, nil }

func TestAddedThenExecThenRemovedInOrder(t *testing.T) {
	m, clk, rec := newTestMirror()
	m.apply(fork(7, 100))
	m.apply(execEv(7, 100, 1))
	m.apply(exit(7, 100))
	clk.advance(5 * time.Second)
	m.expire(clk.now())
	require.Equal(t, []string{"added 7@100", "exec 7@100 rev=1", "removed 7@100"}, rec.log)
	require.Zero(t, m.counters().Live)
}

func TestReconcileRepairsMissedForkAndExit(t *testing.T) {
	m, clk, rec := newTestMirror()
	g := Gen{TGID: 7, StartNS: 100}
	m.reconcile(map[Gen]proctreeFollowedVal{g: {CreatorTgid: 1}}, never)
	require.EqualValues(t, 1, m.counters().RepairAdded)
	require.Equal(t, []string{"added 7@100"}, rec.log)

	m.reconcile(map[Gen]proctreeFollowedVal{}, confirmAll())
	require.EqualValues(t, 1, m.counters().RepairRemoved)
	clk.advance(5 * time.Second)
	m.expire(clk.now())
	require.Equal(t, []string{"added 7@100", "removed 7@100"}, rec.log)
}

func TestReconcileDoesNotRetireWithoutConfirmation(t *testing.T) {
	m, _, _ := newTestMirror()
	m.apply(fork(7, 100))
	m.reconcile(map[Gen]proctreeFollowedVal{}, never)
	require.Equal(t, 1, m.counters().Live)
	require.Zero(t, m.counters().RepairRemoved)
}

// A confirmation that fails is not a confirmation: nothing retires.
func TestReconcileConfirmErrorRetiresNothing(t *testing.T) {
	m, _, _ := newTestMirror()
	m.apply(fork(7, 100))
	m.reconcile(map[Gen]proctreeFollowedVal{}, func(Gen) (bool, error) { return false, errors.New("lookup failed") })
	require.Equal(t, 1, m.counters().Live)
	require.EqualValues(t, 1, m.counters().ConfirmErrors)
}

func TestLostExecDetectedByRevision(t *testing.T) {
	m, _, rec := newTestMirror()
	m.apply(fork(7, 100))
	g := Gen{TGID: 7, StartNS: 100}
	m.reconcile(map[Gen]proctreeFollowedVal{g: {CreatorTgid: 1, ExecRev: 2}}, never)
	require.EqualValues(t, 1, m.counters().ExecRepaired)
	require.Equal(t, 1, rec.count("exec"))

	m.apply(execEv(7, 100, 2))
	m.apply(execEv(7, 100, 1))
	require.Equal(t, 1, rec.count("exec"), "delayed revisions at or below the applied one are ignored")
}

func TestSameInodeReexecIsStillDetected(t *testing.T) {
	m, _, rec := newTestMirror()
	m.apply(fork(7, 100))
	m.apply(execEv(7, 100, 1))
	m.apply(execEv(7, 100, 2)) // the same binary again: only the revision tells
	require.Equal(t, 2, rec.count("exec"))
}

func TestDelayedForkOfOlderLifetimeIsIgnored(t *testing.T) {
	m, _, rec := newTestMirror()
	m.reconcile(map[Gen]proctreeFollowedVal{{TGID: 7, StartNS: 200}: {}}, never)
	rec.log = nil
	m.apply(fork(7, 100))
	require.Empty(t, rec.log)
	require.EqualValues(t, 1, m.counters().StaleIgnored)
}

func TestDelayedRemovedForReusedPIDIsIgnored(t *testing.T) {
	m, clk, rec := newTestMirror()
	m.apply(fork(7, 100))
	m.apply(exit(7, 100))
	m.apply(fork(7, 200))
	require.EqualValues(t, 1, m.counters().PIDReused)
	m.apply(exit(7, 100)) // delayed duplicate of the old lifetime's exit
	clk.advance(10 * time.Second)
	m.expire(clk.now())
	require.Zero(t, rec.count("removed"), "the old tombstone was cancelled; the owner transition handles its state")
	require.Equal(t, 1, m.counters().Live)
}

func TestTombstoneExpiresAfterFiveSeconds(t *testing.T) {
	m, clk, rec := newTestMirror()
	m.apply(fork(7, 100))
	m.apply(exit(7, 100))
	clk.advance(4999 * time.Millisecond)
	m.expire(clk.now())
	require.Zero(t, rec.count("removed"))
	clk.advance(time.Millisecond)
	m.expire(clk.now())
	require.Equal(t, 1, rec.count("removed"))
}

func TestTombstoneCapacityEvictsOldestEarly(t *testing.T) {
	m, _, rec := newTestMirror()
	for i := range uint32(4097) {
		m.apply(fork(1000+i, 1))
		m.apply(exit(1000+i, 1))
	}
	require.EqualValues(t, 1, m.counters().TombstoneEvictedEarly)
	require.Equal(t, []string{"removed 1000@1"}, filter(rec.log, "removed"))
}

func TestDelayedConsumerPastExpiryLosesOnlyEvictedState(t *testing.T) {
	m, clk, rec := newTestMirror()
	rec.onRemoved = func() { clk.advance(6 * time.Second) }
	for i := range uint32(3) {
		m.apply(fork(10+i, 1))
		m.apply(exit(10+i, 1))
	}
	clk.advance(5 * time.Second)
	m.expire(clk.now())
	m.expire(clk.now())
	require.Equal(t, []string{"removed 10@1", "removed 11@1", "removed 12@1"}, filter(rec.log, "removed"))
}

func TestFrozenMirrorTearsNothingDown(t *testing.T) {
	m, clk, rec := newTestMirror()
	for i := range uint32(5000) {
		m.apply(fork(1000+i, 1))
	}
	rec.log = nil
	m.freeze()
	for i := range uint32(5000) {
		m.apply(exit(1000+i, 1))
	}
	m.apply(fork(99999, 1))
	m.reconcile(map[Gen]proctreeFollowedVal{{TGID: 99998, StartNS: 1}: {}}, confirmAll())
	clk.advance(60 * time.Second)
	m.expire(clk.now())
	require.Empty(t, rec.log)
	require.GreaterOrEqual(t, m.counters().TombstonePeak, 5000)
}

func TestPressureQueuedBeforeFreezeTearsNothingDown(t *testing.T) {
	m, clk, rec := newTestMirror()
	var queued []event
	for i := range uint32(5000) {
		m.apply(fork(1000+i, 1))
		queued = append(queued, exit(1000+i, 1))
	}
	m.freeze()
	for _, ev := range queued {
		m.apply(ev)
	}
	clk.advance(60 * time.Second)
	m.expire(clk.now())
	require.Zero(t, rec.count("removed"))
}

func TestFrozenTombstoneListIsBounded(t *testing.T) {
	m, _, rec := newTestMirror()
	m.freeze()
	for i := range uint32(70000) {
		m.apply(fork(1000+i, 1))
		m.apply(exit(1000+i, 1))
	}
	c := m.counters()
	require.Equal(t, 65536, m.tombstoneLen())
	require.EqualValues(t, 4464, c.TombstoneDroppedFrozen)
	require.Zero(t, rec.count("removed"))
}

func TestBootstrapOverflowDedupedPerGeneration(t *testing.T) {
	m, _, _ := newTestMirror()
	for range 3 {
		m.apply(overflowEv(7, 100))
	}
	c := m.counters()
	require.EqualValues(t, 1, c.OverflowProcesses)
	require.Equal(t, []OverflowEntry{{TGID: 7, Comm: "big"}}, c.Overflow)
}

func TestOverflowDedupSaturatesAsALowerBound(t *testing.T) {
	m, _, _ := newTestMirror()
	for range 2 {
		for i := range uint32(5000) {
			m.apply(overflowEv(1000+i, 1))
		}
	}
	c := m.counters()
	require.EqualValues(t, 4096, c.OverflowProcesses)
	require.True(t, c.OverflowSaturated)
	require.Len(t, c.Overflow, 64)
}

func TestSubscriberFailureCountedPerSignal(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	bad := &recorder{signal: SignalInterp, fail: true}
	good := &recorder{signal: SignalCFI}
	m := newMirror(clk.now, []Subscriber{bad, good})
	m.apply(fork(7, 100))
	m.apply(execEv(7, 100, 1))
	c := m.counters()
	require.EqualValues(t, 2, c.Failures[SignalInterp])
	require.Zero(t, c.Failures[SignalCFI])
	require.Equal(t, 2, len(good.log), "one subscriber's failure does not stop the others")
}

func TestPIDReusedIsALowerBound(t *testing.T) {
	m, clk, _ := newTestMirror()
	m.apply(fork(7, 100))
	m.apply(exit(7, 100))
	clk.advance(5 * time.Second)
	m.expire(clk.now()) // tombstone gone; the history still knows 7@100
	for i := range uint32(4096) {
		m.apply(fork(10000+i, 1))
		m.apply(exit(10000+i, 1))
	}
	m.apply(fork(7, 200)) // 7@100 fell out of the 4096-entry history
	require.Zero(t, m.counters().PIDReused)

	m.apply(fork(8, 100))
	m.apply(exit(8, 100))
	clk.advance(5 * time.Second)
	m.expire(clk.now())
	m.apply(fork(8, 200)) // still in history: counted
	require.EqualValues(t, 1, m.counters().PIDReused)
}

// A1: when two generations of one TGID are in the kernel map at once, the
// newer one is the TGID's member whatever order the snapshot yields.
func TestReconcileSelectsNewestGenerationInEitherOrder(t *testing.T) {
	for range 50 { // map iteration order varies run to run
		m, _, rec := newTestMirror()
		live := map[Gen]proctreeFollowedVal{
			{TGID: 7, StartNS: 100}: {},
			{TGID: 7, StartNS: 200}: {},
		}
		m.reconcile(live, never)
		require.Equal(t, []string{"added 7@200"}, rec.log)
	}
}

// A1: once B is current, the older A is never selected again, and A's own
// events are stale; A retires only when confirmed gone.
func TestOlderGenerationIsNeverReselected(t *testing.T) {
	m, clk, rec := newTestMirror()
	m.apply(fork(7, 100))
	m.apply(fork(7, 200))
	rec.log = nil

	live := map[Gen]proctreeFollowedVal{{TGID: 7, StartNS: 100}: {ExecRev: 3}, {TGID: 7, StartNS: 200}: {}}
	m.reconcile(live, never)
	m.apply(execEv(7, 100, 4))
	m.apply(exit(7, 100))
	require.Empty(t, rec.log, "the non-current generation delivers nothing")
	require.Equal(t, 2, m.counters().Live, "A stays pending until confirmed gone")

	m.reconcile(map[Gen]proctreeFollowedVal{{TGID: 7, StartNS: 200}: {}}, func(g Gen) (bool, error) {
		return g.StartNS == 100, nil
	})
	clk.advance(5 * time.Second)
	m.expire(clk.now())
	require.Equal(t, []string{"removed 7@100"}, rec.log)
	require.Equal(t, 1, m.counters().Live)
}

func filter(log []string, prefix string) []string {
	var out []string
	for _, l := range log {
		if len(l) >= len(prefix) && l[:len(prefix)] == prefix {
			out = append(out, l)
		}
	}
	return out
}

// Total counts every generation ever admitted; Peak is the largest live
// population; Live is the population now.
func TestTotalCountsSequentialLifetimes(t *testing.T) {
	m, _, _ := newTestMirror()
	m.apply(fork(7, 100))
	m.apply(exit(7, 100))
	m.apply(fork(8, 100))
	m.apply(exit(8, 100))
	c := m.counters()
	require.Equal(t, 2, c.Total)
	require.Equal(t, 1, c.Peak)
	require.Zero(t, c.Live)
}

// A retired generation stays retired after it leaves the bounded history:
// its delayed fork is stale, so it is never Added (nor Removed) twice.
func TestRetiredGenerationIsNotResurrectedAfterHistoryWraps(t *testing.T) {
	m, clk, rec := newTestMirror()
	a := Gen{TGID: 7, StartNS: 100}
	m.reconcile(map[Gen]proctreeFollowedVal{a: {}}, never)
	m.reconcile(map[Gen]proctreeFollowedVal{}, confirmAll())
	clk.advance(5 * time.Second)
	m.expire(clk.now())
	for i := range uint32(retiredHistoryCap + 10) {
		m.apply(fork(10000+i, 1))
		m.apply(exit(10000+i, 1))
	}
	_, inHistory := m.retiredSet[a]
	require.False(t, inHistory, "the test must cross the history capacity")

	rec.log = nil
	m.apply(fork(7, 100)) // the original, delayed fork record of A
	require.Empty(t, filter(rec.log, "added 7@"))
	_, member := m.members[a]
	require.False(t, member)
}

// Generations that retired before any subscriber attached were never Added
// to it, so attaching drops their tombstones without a Removed.
func TestAttachDropsTombstonesNoSubscriberSaw(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	m := newMirror(clk.now, nil)
	m.apply(fork(7, 100))
	m.apply(exit(7, 100))
	m.apply(fork(8, 100))
	rec := &recorder{signal: SignalCFI}
	m.attach([]Subscriber{rec})
	clk.advance(10 * time.Second)
	m.expire(clk.now())
	require.Equal(t, []string{"added 8@100"}, rec.log)
}

// An older generation still pending when the subscriber attached is not
// replayed, so its later retirement must not reach that subscriber either.
func TestUnreplayedPendingGenerationNeverDeliversRemoved(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	m := newMirror(clk.now, nil)
	m.apply(fork(7, 100))
	m.apply(fork(7, 200)) // 7@100 is now pending, not current
	rec := &recorder{signal: SignalCFI}
	m.attach([]Subscriber{rec})
	require.Equal(t, []string{"added 7@200"}, rec.log)

	m.reconcile(map[Gen]proctreeFollowedVal{{TGID: 7, StartNS: 200}: {}}, func(g Gen) (bool, error) { return g.StartNS == 100, nil })
	clk.advance(10 * time.Second)
	m.expire(clk.now())
	require.Equal(t, []string{"added 7@200"}, rec.log, "7@100 was never Added to this subscriber")
}

// A tombstone cancelled by PID reuse never delivers Removed, so its delivery
// record must go with it: reusing one PID many times stays bounded.
func TestRepeatedPIDReuseKeepsDeliveryRecordBounded(t *testing.T) {
	m, _, rec := newTestMirror()
	for i := range uint64(10000) {
		m.apply(fork(7, 100+i))
		m.apply(exit(7, 100+i))
	}
	require.LessOrEqual(t, len(m.delivered), 1)
	require.Zero(t, rec.count("removed"))
}

// Frozen tombstones dropped past the frozen cap never deliver either.
func TestFrozenDropForgetsDeliveryRecord(t *testing.T) {
	m, _, _ := newTestMirror()
	for i := range uint32(70000) {
		m.apply(fork(1000+i, 1))
	}
	m.freeze()
	for i := range uint32(70000) {
		m.apply(exit(1000+i, 1))
	}
	require.LessOrEqual(t, len(m.delivered), 65536)
}

// A process's name outlives its membership: a sample collected after the
// process exited, and after its tombstone expired, still has its comm.
func TestCommOutlivesTheMember(t *testing.T) {
	m, clk, _ := newTestMirror()
	ev := fork(7, 100)
	ev.comm = "python3"
	m.apply(ev)
	ex := execEv(7, 100, 1)
	ex.comm = "rust-workload"
	m.apply(ex)
	m.apply(exit(7, 100))
	clk.advance(5 * time.Second)
	m.expire(clk.now())

	tr := &Tracker{mirror: m}
	tr.publish()
	require.Equal(t, "rust-workload", tr.Comm(7))
}

// A member found by reconciliation (the bootstrap's members among them) has
// no fork event to carry its name: it is read when the member is added.
func TestReconciledMemberHasItsComm(t *testing.T) {
	m, _, rec := newTestMirror()
	m.commOf = func(tgid uint32) string {
		if tgid == 7 {
			return "gunicorn"
		}
		return ""
	}
	m.reconcile(map[Gen]proctreeFollowedVal{{TGID: 7, StartNS: 100}: {CreatorTgid: 1}}, never)
	require.Equal(t, []string{"added 7@100"}, rec.log)
	tr := &Tracker{mirror: m}
	tr.publish()
	require.Equal(t, "gunicorn", tr.Comm(7))
}
