package gpuquota

import (
	"errors"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func key(n uint32) Key { return Key{TGID: n, StartNS: uint64(n) * 1000} }

// request runs the handler's protocol: Begin, and Attach when the step asks
// for a watch. watched is what the watcher's Add would have returned.
func request(l *Ledger, k Key, watched bool) Decision {
	st := l.Begin(k)
	switch st.Kind {
	case StepReserved, StepNeedsWatch:
		return l.Attach(k, watched)
	default:
		return st.Decision
	}
}

// grant asks for k and, on 'G', reports a clean first write.
func grant(t *testing.T, l *Ledger, k Key) byte {
	t.Helper()
	d := request(l, k, true)
	if d.Reply == 'G' {
		l.FirstWrite(k, false)
	}
	return d.Reply
}

func snap(l *Ledger) Report { return l.Snapshot(time.Now(), 30*time.Second) }

func TestPercentGrantsAtAskerOrdinals(t *testing.T) {
	l := New(Limit{Percent: 10}, 4096)
	var granted []int
	for i := 1; i <= 64; i++ {
		if grant(t, l, key(uint32(i))) == 'G' {
			granted = append(granted, i)
		}
	}
	want := []int{1, 11, 21, 31, 41, 51, 61}
	if len(granted) != len(want) {
		t.Fatalf("granted ordinals %v, want %v", granted, want)
	}
	for i := range want {
		if granted[i] != want[i] {
			t.Fatalf("granted ordinals %v, want %v", granted, want)
		}
	}
	if r := snap(l); r.Charged != 7 || r.Live != 64 || r.Target != 7 {
		t.Fatalf("charged=%d live=%d target=%d, want 7 64 7", r.Charged, r.Live, r.Target)
	}
}

func TestPercentShrinkReportsOvershootWithoutWrap(t *testing.T) {
	l := New(Limit{Percent: 10, Min: 1}, 4096)
	for i := 1; i <= 64; i++ {
		grant(t, l, key(uint32(i)))
	}
	// Every dormant candidate dies; the 7 granted ones live on.
	for i := 1; i <= 64; i++ {
		if st, _ := l.state(key(uint32(i))); st == Denied {
			l.Released(key(uint32(i)))
		}
	}
	r := snap(l)
	if r.Live != 7 || r.Charged != 7 {
		t.Fatalf("live=%d charged=%d, want 7 7", r.Live, r.Charged)
	}
	if r.Target != 1 || r.Overshoot != 6 || !r.Exhausted {
		t.Fatalf("target=%d overshoot=%d exhausted=%v, want 1 6 true", r.Target, r.Overshoot, r.Exhausted)
	}
	// No one is deactivated, and a new lifetime is refused.
	if grant(t, l, key(1000)) != 'D' {
		t.Fatal("a new lifetime was granted while overshooting")
	}
	// Even the last granted worker dying leaves no negative or wrapped count.
	for i := 1; i <= 64; i++ {
		l.Released(key(uint32(i)))
	}
	l.Released(key(1000))
	r = snap(l)
	if r.Live != 0 || r.Charged != 0 || r.Overshoot != 0 || r.Target != 1 || r.Exhausted {
		t.Fatalf("after every death: %+v", r)
	}
}

func TestCandidatesAndChargesAreSeparate(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	if grant(t, l, key(1)) != 'G' || grant(t, l, key(2)) != 'D' {
		t.Fatal("want G then D")
	}
	r := snap(l)
	if r.Live != 2 || r.Charged != 1 || r.Granted != 1 || r.Denied != 1 {
		t.Fatalf("live=%d charged=%d granted=%d denied=%d", r.Live, r.Charged, r.Granted, r.Denied)
	}
}

func TestFirstWriteZeroByteRollsBack(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	if d := request(l, key(1), true); d.Reply != 'G' {
		t.Fatalf("reply %c", d.Reply)
	}
	l.FirstWrite(key(1), true)
	if st, _ := l.state(key(1)); st != RolledBack {
		t.Fatalf("state %v, want RolledBack", st)
	}
	r := snap(l)
	if r.Charged != 0 || r.Live != 1 || r.RolledBack != 1 {
		t.Fatalf("charged=%d live=%d rolled_back=%d", r.Charged, r.Live, r.RolledBack)
	}
	// The slot is free for someone else.
	if grant(t, l, key(2)) != 'G' {
		t.Fatal("the rolled-back slot was not reusable")
	}
}

func TestSuccessfulFirstWriteThenFailedDuplicateStaysCharged(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	grant(t, l, key(1))
	d := request(l, key(1), true)
	if d.Reply != 'G' || !d.Cached {
		t.Fatalf("duplicate got %+v, want cached G", d)
	}
	l.FirstWrite(key(1), true) // the resend failed cleanly: changes nothing
	if st, _ := l.state(key(1)); st != Granted {
		t.Fatalf("state %v, want Granted", st)
	}
	if r := snap(l); r.Charged != 1 {
		t.Fatalf("charged=%d", r.Charged)
	}
}

func TestDuplicateRequestsReuseTheFirstDecision(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	grant(t, l, key(1))
	grant(t, l, key(2))
	l.Released(key(1)) // capacity grows
	if d := request(l, key(2), true); d.Reply != 'D' || !d.Cached {
		t.Fatalf("denied duplicate got %+v, want cached D", d)
	}
	if r := snap(l); r.Live != 1 || r.Denied != 1 {
		t.Fatalf("live=%d denied=%d: a duplicate became a second candidate", r.Live, r.Denied)
	}
}

func TestRolledBackAndDeniedStayDormantForLife(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	request(l, key(1), true)
	l.FirstWrite(key(1), true)
	grant(t, l, key(2)) // takes the slot back
	l.Released(key(2))  // and frees it again
	if d := request(l, key(1), true); d.Reply != 'D' {
		t.Fatalf("rolled-back lifetime got %c", d.Reply)
	}
}

func TestLedgerFullDeniesWithoutEvicting(t *testing.T) {
	l := New(Limit{Count: 8}, 2)
	grant(t, l, key(1))
	grant(t, l, key(2))
	st := l.Begin(key(3))
	if st.Kind != StepFull || st.Decision.Reply != 'D' {
		t.Fatalf("third key got %+v, want StepFull D", st)
	}
	r := snap(l)
	if r.DeniedLedgerFull != 1 || r.Live != 2 || r.Charged != 2 {
		t.Fatalf("denied_ledger_full=%d live=%d charged=%d", r.DeniedLedgerFull, r.Live, r.Charged)
	}
	for _, k := range []Key{key(1), key(2)} {
		if _, ok := l.state(k); !ok {
			t.Fatalf("%v was evicted", k)
		}
	}
}

func TestBootstrapLargerThanLedgerFails(t *testing.T) {
	l := New(Limit{Count: 4}, 2)
	if err := l.Bootstrap(key(1), true); err != nil {
		t.Fatal(err)
	}
	if err := l.Bootstrap(key(1), true); err != nil {
		t.Fatalf("a duplicate bootstrap must dedup: %v", err)
	}
	if err := l.Bootstrap(key(2), false); err != nil {
		t.Fatal(err)
	}
	if err := l.Bootstrap(key(3), true); !errors.Is(err, ErrLedgerFull) {
		t.Fatalf("err = %v, want ErrLedgerFull", err)
	}
}

func TestUnwatchedChargeRaisesPercentTarget(t *testing.T) {
	l := New(Limit{Percent: 10}, 4096)
	for i := 1; i <= 20; i++ {
		if err := l.Bootstrap(key(uint32(i)), false); err != nil {
			t.Fatal(err)
		}
	}
	r := snap(l)
	if r.Live != 20 || r.Target != 2 || r.UnwatchedCharged != 20 || r.Unknown != 20 {
		t.Fatalf("live=%d target=%d unwatched=%d unknown=%d", r.Live, r.Target, r.UnwatchedCharged, r.Unknown)
	}
}

func TestReleaseIsIdempotent(t *testing.T) {
	l := New(Limit{Count: 2}, 16)
	grant(t, l, key(1))
	l.Released(key(1))
	l.Released(key(1))
	l.Released(key(99)) // never seen
	r := snap(l)
	if r.ReleasedDead != 1 || r.Live != 0 || r.Charged != 0 {
		t.Fatalf("released_dead=%d live=%d charged=%d", r.ReleasedDead, r.Live, r.Charged)
	}
}

func TestCapacityOneOverflowAddsNothing(t *testing.T) {
	l := New(Limit{Count: 1}, 1)
	grant(t, l, key(1))
	for i := 2; i <= 11; i++ {
		if st := l.Begin(key(uint32(i))); st.Kind != StepFull {
			t.Fatalf("key %d: %+v, want StepFull", i, st)
		}
		if l.WatchFor(key(uint32(i))) {
			t.Fatalf("key %d: a watch is wanted for a key with no record", i)
		}
	}
	if n := l.records(); n != 1 {
		t.Fatalf("records = %d, want 1", n)
	}
}

func TestDeathBeforeAttachLeavesNoPhantom(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	if st := l.Begin(key(1)); st.Kind != StepReserved {
		t.Fatalf("%+v", st)
	}
	if !l.WatchFor(key(1)) {
		t.Fatal("a reserved key wants its watch")
	}
	l.Released(key(1)) // the watcher saw it die right after Add
	if d := l.Attach(key(1), true); !d.Drop {
		t.Fatalf("Attach after death = %+v, want Drop", d)
	}
	r := snap(l)
	if r.Live != 0 || r.Charged != 0 || l.records() != 0 || r.ReleasedDead != 0 {
		t.Fatalf("phantom: live=%d charged=%d records=%d released=%d", r.Live, r.Charged, l.records(), r.ReleasedDead)
	}
}

func TestUnboundReservationIsRemoved(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	l.Begin(key(1))
	if d := l.Attach(key(1), false); d.Reply != 'D' || d.Drop {
		t.Fatalf("%+v, want D", d)
	}
	if l.records() != 0 || snap(l).DeniedUnbound != 1 {
		t.Fatalf("records=%d unbound=%d", l.records(), snap(l).DeniedUnbound)
	}
}

func TestUnwatchedUnknownNeedsWatchBeforeG(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	_ = l.Bootstrap(key(1), false)
	_ = l.Bootstrap(key(2), false)
	if st := l.Begin(key(1)); st.Kind != StepNeedsWatch {
		t.Fatalf("%+v, want StepNeedsWatch", st)
	}
	if d := l.Attach(key(1), false); d.Reply != 'D' {
		t.Fatalf("unwatched unknown got %c, want D", d.Reply)
	}
	if st, _ := l.state(key(1)); st != UnknownDenied {
		t.Fatalf("state %v, want UnknownDenied", st)
	}
	if snap(l).Charged != 2 {
		t.Fatal("the unknown charge was dropped")
	}

	if st := l.Begin(key(2)); st.Kind != StepNeedsWatch {
		t.Fatalf("%+v", st)
	}
	if d := l.Attach(key(2), true); d.Reply != 'G' {
		t.Fatalf("watched unknown with capacity got %c, want G", d.Reply)
	}
	if st, _ := l.state(key(2)); st != UnknownGranted {
		t.Fatalf("state %v", st)
	}
	if snap(l).Charged != 2 {
		t.Fatal("an unknown grant took a second charge")
	}
}

func TestReleaseOfOldGenerationDoesNotTouchNew(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	old := Key{TGID: 7, StartNS: 1}
	cur := Key{TGID: 7, StartNS: 2}
	grant(t, l, old)
	l.Released(old)
	if grant(t, l, cur) != 'G' {
		t.Fatal("new generation not granted")
	}
	l.Released(old) // a late, duplicate death of the old generation
	if st, ok := l.state(cur); !ok || st != Granted {
		t.Fatalf("new generation: %v %v", st, ok)
	}
	if snap(l).Charged != 1 {
		t.Fatal("the old generation's death released the new one")
	}
}

func TestGenerationChurnHoldsCapacity(t *testing.T) {
	l := New(Limit{Count: 2}, 4)
	for gen := uint64(1); gen <= 100; gen++ {
		a := Key{TGID: 1, StartNS: gen}
		b := Key{TGID: 2, StartNS: gen}
		if grant(t, l, a) != 'G' || grant(t, l, b) != 'G' {
			t.Fatalf("generation %d not granted", gen)
		}
		if r := snap(l); r.Charged != 2 {
			t.Fatalf("generation %d: charged=%d", gen, r.Charged)
		}
		l.Released(a)
		l.Released(b)
	}
	if l.records() != 0 {
		t.Fatalf("records leaked: %d", l.records())
	}
}

func TestHealthUnhealthyAfterT(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	for i := uint32(1); i <= 3; i++ {
		grant(t, l, key(i))
	}
	t0 := time.Now()
	l.launchSeenAt(key(1), t0) // launches, no valid exec
	l.launchSeenAt(key(2), t0)
	l.ValidExec(key(2)) // confirmed
	// key(3): no launches at all
	r := l.Snapshot(t0.Add(10*time.Second), 30*time.Second)
	if r.Unhealthy != 0 || r.NotConfirmed != 2 {
		t.Fatalf("before T: unhealthy=%d not_confirmed=%d", r.Unhealthy, r.NotConfirmed)
	}
	r = l.Snapshot(t0.Add(31*time.Second), 30*time.Second)
	if r.Unhealthy != 1 || r.NotConfirmed != 1 {
		t.Fatalf("after T: unhealthy=%d not_confirmed=%d", r.Unhealthy, r.NotConfirmed)
	}
}

func TestUnknownAboveLimitIsExhausted(t *testing.T) {
	l := New(Limit{Count: 4}, 128)
	for i := uint32(1); i <= 64; i++ {
		_ = l.Bootstrap(key(i), true)
	}
	r := snap(l)
	if !r.Exhausted || r.Overshoot != 60 {
		t.Fatalf("exhausted=%v overshoot=%d", r.Exhausted, r.Overshoot)
	}
	// Queued first requests from unknown lifetimes: charged-1 = 63 >= 4.
	for i := uint32(1); i <= 64; i++ {
		if d := request(l, key(i), true); d.Reply != 'D' {
			t.Fatalf("unknown %d activated beyond capacity", i)
		}
	}
	if grant(t, l, key(1000)) != 'D' {
		t.Fatal("a new lifetime was granted while exhausted")
	}
	if snap(l).Charged != 64 {
		t.Fatal("an unknown charge was dropped")
	}
}

func TestUnknownEqualLimitEachFirstRequestGetsG(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	for i := uint32(1); i <= 4; i++ {
		_ = l.Bootstrap(key(i), true)
	}
	for i := uint32(1); i <= 4; i++ {
		if d := request(l, key(i), true); d.Reply != 'G' {
			t.Fatalf("unknown %d got %c, want G", i, d.Reply)
		}
		if c := snap(l).Charged; c != 4 {
			t.Fatalf("charged=%d after unknown %d", c, i)
		}
	}
	if grant(t, l, key(5)) != 'D' {
		t.Fatal("a fifth, new lifetime was granted")
	}
	if r := snap(l); r.UnknownGranted != 4 {
		t.Fatalf("unknown_granted=%d", r.UnknownGranted)
	}
}

func TestUnknownDeniedDuplicateAfterGrowthStillD(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	_ = l.Bootstrap(key(1), true)
	_ = l.Bootstrap(key(2), true)
	if d := request(l, key(2), true); d.Reply != 'D' { // charged-1 = 1, not < 1
		t.Fatalf("got %c", d.Reply)
	}
	l.Released(key(1)) // capacity grows
	if d := request(l, key(2), true); d.Reply != 'D' || !d.Cached {
		t.Fatalf("unknown-denied duplicate got %+v, want cached D", d)
	}
	if snap(l).Charged != 1 {
		t.Fatal("the unknown-denied charge was dropped")
	}
}

func TestTwoUnknownLeaveTwoGrants(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	_ = l.Bootstrap(key(1), true)
	_ = l.Bootstrap(key(2), true)
	got := 0
	for i := uint32(10); i < 14; i++ {
		if grant(t, l, key(i)) == 'G' {
			got++
		}
	}
	if got != 2 {
		t.Fatalf("new grants = %d, want 2", got)
	}
}

func TestEnrollPrecedence(t *testing.T) {
	l := New(Limit{Count: 2}, 16)
	grant(t, l, key(101))         // granted (charged 1)
	request(l, key(5), true)      // granted (charged 2) ...
	l.FirstWrite(key(5), true)    // ... and rolled back (charged 1)
	_ = l.Bootstrap(key(2), true) // unknown (charged 2)
	grant(t, l, key(3))           // denied: 2 < 2 is false
	if st, _ := l.state(key(3)); st != Denied {
		t.Fatalf("setup: key(3) is %v", st)
	}
	for _, tc := range []struct {
		name string
		k    Key
		want EnrollClass
	}{
		{"granted", key(101), EnrollGranted},
		{"unknown", key(2), EnrollAdopted},
		{"denied", key(3), EnrollNoncompliant},
		{"rolled-back", key(5), EnrollNoncompliant},
		{"stranger", key(77), EnrollNoncompliant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := l.Enroll(tc.k); got != tc.want {
				t.Fatalf("Enroll = %v, want %v", got, tc.want)
			}
			if !l.CFIAllowed(tc.k) {
				t.Fatal("a served enroll client must get CFI")
			}
		})
	}
	r := snap(l)
	if r.Adopted != 1 || r.Noncompliant != 3 {
		t.Fatalf("adopted=%d noncompliant=%d", r.Adopted, r.Noncompliant)
	}
	if _, ok := l.state(key(77)); ok {
		t.Fatal("a noncompliant stranger became a candidate")
	}
	// The unknown keeps its charge after adoption.
	if st, _ := l.state(key(2)); st != Unknown {
		t.Fatalf("adopted unknown state %v", st)
	}
}

func TestForkedChildOfGrantedWorkerIsNotCharged(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	grant(t, l, key(1))
	child := Key{TGID: 2, StartNS: 99}
	if got := l.Enroll(child); got != EnrollNoncompliant {
		t.Fatalf("child = %v", got)
	}
	r := snap(l)
	if r.Charged != 1 || r.Live != 1 || r.Noncompliant != 1 {
		t.Fatalf("charged=%d live=%d noncompliant=%d", r.Charged, r.Live, r.Noncompliant)
	}
}

func TestCFIAllowedOnlyForPermittedLifetimes(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	grant(t, l, key(1))
	grant(t, l, key(2))
	_ = l.Bootstrap(key(3), true)
	if !l.CFIAllowed(key(1)) {
		t.Fatal("granted")
	}
	if l.CFIAllowed(key(2)) {
		t.Fatal("denied")
	}
	if l.CFIAllowed(key(3)) {
		t.Fatal("unadopted unknown")
	}
	l.ValidExec(key(3))
	if !l.CFIAllowed(key(3)) {
		t.Fatal("unknown adopted on valid data")
	}
}

func TestReportLine(t *testing.T) {
	r := Report{Mode: "count 4", Target: 4, Live: 6, Charged: 4, Granted: 4, Denied: 2, Exhausted: true}
	want := "gpu_workers: mode=count 4 target=4 live=6 charged=4 granted=4 unknown=0 adopted=0 rolled_back=0 denied=2 denied_throttled=0 denied_ledger_full=0 unknown_granted=0 unknown_denied=0 released_dead=0 unwatched_charged=0 noncompliant=0 overshoot=0 exhausted=true unhealthy=0 not_confirmed=0"
	if got := r.Line(); got != want {
		t.Fatalf("Line()\n got %s\nwant %s", got, want)
	}
}

// TestCapInvariantUnderRandomOps drives the ledger with random requests,
// write outcomes, deaths and restarts, and checks GrantQuota.tla's safety
// properties after every step:
//
//   - Cap: charged <= max(N, unknowns charged at the last bootstrap);
//   - ChargedCovers: every lifetime a 'G' may have reached is charged;
//   - NoRevoke: a live lifetime that may have received 'G' is never released.
func TestCapInvariantUnderRandomOps(t *testing.T) {
	const n, keys, ops = 4, 32, 10000
	rng := rand.New(rand.NewPCG(1, 2))
	gen := make([]uint64, keys) // current generation per tgid; a death bumps it
	for i := range gen {
		gen[i] = 1
	}
	cur := func(i int) Key { return Key{TGID: uint32(i + 1), StartNS: gen[i]} }
	mayHave := map[Key]bool{} // lifetimes a 'G' may have reached, live only
	asked := map[Key]bool{}   // lifetimes that asked (they map the shim)
	l := New(Limit{Count: n}, 64)
	boot := 0

	for op := range ops {
		i := rng.IntN(keys)
		k := cur(i)
		switch rng.IntN(10) {
		case 0, 1, 2, 3: // a request, with a random watch outcome
			asked[k] = true
			d := request(l, k, rng.IntN(8) != 0)
			if d.Reply == 'G' {
				zero := rng.IntN(4) == 0
				l.FirstWrite(k, zero)
				if !zero {
					mayHave[k] = true
				}
				if st, _ := l.state(k); st == UnknownGranted {
					mayHave[k] = true
				}
			}
		case 4, 5: // death of the current generation
			l.Released(k)
			delete(mayHave, k)
			delete(asked, k)
			gen[i]++
		case 6:
			l.Enroll(k)
		case 7:
			l.ValidExec(k)
		case 8: // a duplicate of a lifetime that already decided
			if asked[k] {
				request(l, k, true)
			}
		case 9: // rarely, restart: a fresh ledger bootstraps every asker
			if rng.IntN(20) != 0 {
				continue
			}
			l = New(Limit{Count: n}, 64)
			boot = 0
			for a := range asked {
				if err := l.Bootstrap(a, rng.IntN(4) != 0); err != nil {
					t.Fatalf("op %d: bootstrap: %v", op, err)
				}
				boot++
			}
			for k := range mayHave {
				if !asked[k] {
					delete(mayHave, k)
				}
			}
		}

		r := snap(l)
		if r.Charged > max(n, boot) {
			t.Fatalf("op %d: Cap: charged=%d > max(%d, %d)", op, r.Charged, n, boot)
		}
		for k := range mayHave {
			st, ok := l.state(k)
			if !ok || !l.charged(k) {
				t.Fatalf("op %d: ChargedCovers/NoRevoke: %v may hold G but is %v (present=%v)", op, k, st, ok)
			}
		}
	}
}

func TestNoncompliantMemoryStaysBoundedUnderChurn(t *testing.T) {
	l := New(Limit{Count: 1}, 16)
	live := Key{TGID: 1, StartNS: 1}
	l.Enroll(live) // a long-lived noncompliant client
	for i := range 5 * noncompliantMax {
		k := Key{TGID: uint32(10 + i), StartNS: uint64(i + 1)}
		l.Enroll(k)
		l.Released(k)
	}
	if n := len(l.noncompliant); n > noncompliantMax {
		t.Fatalf("noncompliant map holds %d, bound %d", n, noncompliantMax)
	}
	if n := len(l.noncompliantOrder); n > 2*noncompliantMax {
		t.Fatalf("noncompliant order holds %d, bound %d", n, 2*noncompliantMax)
	}
	if !l.CFIAllowed(live) {
		t.Fatal("the live noncompliant client lost CFI to churn of dead ones")
	}
	// Filling the set with live clients still evicts oldest-first.
	for i := range noncompliantMax + 10 {
		l.Enroll(Key{TGID: uint32(100000 + i), StartNS: 1})
	}
	if n := len(l.noncompliant); n > noncompliantMax {
		t.Fatalf("map holds %d after filling", n)
	}
	if n := len(l.noncompliantOrder); n > 2*noncompliantMax {
		t.Fatalf("order holds %d after filling", n)
	}
	if !l.CFIAllowed(Key{TGID: uint32(100000 + noncompliantMax + 9), StartNS: 1}) {
		t.Fatal("the newest live client was evicted")
	}
}

func TestZeroTimeExecsCountedPerLifetime(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	grant(t, l, key(1))
	grant(t, l, key(2))
	l.ZeroTimeExec(key(1))
	l.ZeroTimeExec(key(1))
	l.ValidExec(key(2))
	l.ZeroTimeExec(key(99)) // no record: ignored
	if _, _, z, ok := l.Counters(key(1)); !ok || z != 2 {
		t.Fatalf("key(1) zero-time = %d %v, want 2", z, ok)
	}
	if _, v, z, _ := l.Counters(key(2)); v != 1 || z != 0 {
		t.Fatalf("key(2) valid=%d zero=%d", v, z)
	}
	if _, _, _, ok := l.Counters(key(99)); ok {
		t.Fatal("a key with no record has counters")
	}
}

func TestHealthCountersKeptPerLifetimeWithoutBatches(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	grant(t, l, key(1))
	l.Health(key(1), HealthCounters{EnableFailed: 1})
	r := l.Snapshot(time.Now(), 30*time.Second)
	if len(r.Lifetimes) != 1 {
		t.Fatalf("lifetimes = %+v", r.Lifetimes)
	}
	w := r.Lifetimes[0]
	if w.TGID != 1 || w.StartNS != 1000 || w.EnableFailed != 1 || w.State != "granted" || w.Health != "not_confirmed" || w.LastValidAge >= 0 {
		t.Fatalf("lifetime %+v", w)
	}
	// Counters only grow: an older snapshot never lowers them.
	l.Health(key(1), HealthCounters{EnableFailed: 0, Execs: 5})
	if w := l.Snapshot(time.Now(), 30*time.Second).Lifetimes[0]; w.EnableFailed != 1 || w.Execs != 5 {
		t.Fatalf("after an older snapshot: %+v", w)
	}
}

func TestHealthEnableFailedIsUnhealthyAfterT(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	grant(t, l, key(1))
	t0 := time.Now()
	l.healthAt(key(1), HealthCounters{EnableFailed: 1}, t0)
	if r := l.Snapshot(t0.Add(10*time.Second), 30*time.Second); r.Unhealthy != 0 {
		t.Fatalf("unhealthy before T: %d", r.Unhealthy)
	}
	r := l.Snapshot(t0.Add(31*time.Second), 30*time.Second)
	if r.Unhealthy != 1 || r.Lifetimes[0].Health != "unhealthy" {
		t.Fatalf("after T: unhealthy=%d %+v", r.Unhealthy, r.Lifetimes)
	}
	// One valid execution confirms it, and it drops off the list only if it
	// also has no enable failures; here it stays listed for the failure.
	l.ValidExec(key(1))
	r = l.Snapshot(t0.Add(40*time.Second), 30*time.Second)
	if r.Unhealthy != 0 || len(r.Lifetimes) != 1 || r.Lifetimes[0].Health != "confirmed" {
		t.Fatalf("after a valid exec: %+v", r.Lifetimes)
	}
}

func TestHealthListCappedAt64(t *testing.T) {
	l := New(Limit{Count: 100}, 200)
	for i := uint32(1); i <= 66; i++ {
		grant(t, l, key(i))
	}
	r := l.Snapshot(time.Now(), 30*time.Second)
	if len(r.Lifetimes) != 64 || r.LifetimesMore != 2 {
		t.Fatalf("listed %d, more %d", len(r.Lifetimes), r.LifetimesMore)
	}
	lines := r.Lines()
	if lines[0] != r.Line() {
		t.Fatalf("first line %q", lines[0])
	}
	if got := lines[len(lines)-1]; got != "gpu_worker: +2 more" {
		t.Fatalf("last line %q", got)
	}
	if !strings.HasPrefix(lines[1], "gpu_grant: ") {
		t.Fatalf("second line %q, want the grant line", lines[1])
	}
	if len(lines) != 2+64+1 {
		t.Fatalf("%d lines", len(lines))
	}
	want := "gpu_worker: pid=1 start_ns=1000 state=granted health=not_confirmed enable_failed=0 enabled=0 execs=0 zero_time=0 last_valid_age=n/a"
	if lines[2] != want {
		t.Fatalf("detail line\n got %s\nwant %s", lines[2], want)
	}
}

// A health record is sent only by a worker granted in grant mode, after its
// CUPTI started: proof of activation, like a valid execution. It adopts an
// unknown lifetime (keeping its one charge), so a restarted collector lists
// the worker's health.
func TestHealthRecordAdoptsUnknown(t *testing.T) {
	l := New(Limit{Count: 4}, 16)
	_ = l.Bootstrap(key(1), true)
	l.Health(key(1), HealthCounters{EnableFailed: 1})
	if !l.CFIAllowed(key(1)) {
		t.Fatal("not adopted")
	}
	r := l.Snapshot(time.Now(), 30*time.Second)
	if r.Adopted != 1 || r.Charged != 1 || len(r.Lifetimes) != 1 || r.Lifetimes[0].State != "unknown" {
		t.Fatalf("adopted=%d charged=%d lifetimes=%+v", r.Adopted, r.Charged, r.Lifetimes)
	}
}
