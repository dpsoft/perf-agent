package ehmaps_test

import (
	"testing"

	"github.com/dpsoft/perf-agent/unwind/ehmaps"
)

// TestRefcountIncrement verifies that Acquire on the same tableID from
// multiple PIDs increments the refcount rather than re-compiling.
func TestRefcountIncrement(t *testing.T) {
	rc := ehmaps.NewRefcountTable()
	const tid uint64 = 0x42

	if got := rc.Acquire(tid, 100); got != 1 {
		t.Fatalf("first acquire: refcount=%d, want 1", got)
	}
	if got := rc.Acquire(tid, 200); got != 2 {
		t.Fatalf("second acquire: refcount=%d, want 2", got)
	}
	if got := rc.Release(tid, 100); got != 1 {
		t.Fatalf("release pid 100: refcount=%d, want 1", got)
	}
	if got := rc.Release(tid, 200); got != 0 {
		t.Fatalf("release pid 200: refcount=%d, want 0 (evictable)", got)
	}
}

// TestRefcountDoubleAcquireSamePID is a no-op by design — acquiring
// the same (tid, pid) pair twice counts as one reference.
func TestRefcountDoubleAcquireSamePID(t *testing.T) {
	rc := ehmaps.NewRefcountTable()
	const tid uint64 = 0x42
	rc.Acquire(tid, 100)
	if got := rc.Acquire(tid, 100); got != 1 {
		t.Fatalf("re-acquire same pid: refcount=%d, want 1 (idempotent)", got)
	}
	if got := rc.Release(tid, 100); got != 0 {
		t.Fatalf("release after re-acquire: refcount=%d, want 0", got)
	}
}

// TestRefcountReleaseUntracked returns 0 without error.
func TestRefcountReleaseUntracked(t *testing.T) {
	rc := ehmaps.NewRefcountTable()
	if got := rc.Release(0x99, 42); got != 0 {
		t.Fatalf("release untracked: refcount=%d, want 0", got)
	}
}

// Two preparations of one binary hold one table through two leases: the
// table stays referenced until both release, whichever goes first.
func TestTwoLeasesOnOneTableAreIndependent(t *testing.T) {
	s := ehmaps.NewTableStore(nil, nil)
	rc := ehmaps.NewRefcountTable()
	const tid uint64 = 0x42
	a, b := s.NewLease(), s.NewLease()
	if a == b {
		t.Fatalf("leases must be distinct, got %d twice", a)
	}
	if got := rc.Acquire(tid, a); got != 1 {
		t.Fatalf("lease a: refcount=%d, want 1", got)
	}
	if got := rc.Acquire(tid, b); got != 2 {
		t.Fatalf("lease b: refcount=%d, want 2", got)
	}
	if got := rc.Release(tid, a); got != 1 {
		t.Fatalf("releasing a must leave b's reference: refcount=%d, want 1", got)
	}
	if got := rc.Release(tid, b); got != 0 {
		t.Fatalf("release b: refcount=%d, want 0", got)
	}
}

// A PID holder is idempotent per PID, as before, and never collides with a
// lease.
func TestPIDHolderKeepsLegacySemantics(t *testing.T) {
	s := ehmaps.NewTableStore(nil, nil)
	rc := ehmaps.NewRefcountTable()
	const tid uint64 = 0x42
	p := ehmaps.PIDHolder(100)
	rc.Acquire(tid, p)
	if got := rc.Acquire(tid, ehmaps.PIDHolder(100)); got != 1 {
		t.Fatalf("PID holder re-acquire: refcount=%d, want 1", got)
	}
	l := s.NewLease()
	if uint64(l) < 1<<32 || uint64(p) >= 1<<32 {
		t.Fatalf("PID holders are below 2^32 and leases above: pid=%d lease=%d", p, l)
	}
	if got := rc.Acquire(tid, l); got != 2 {
		t.Fatalf("a lease next to a PID holder: refcount=%d, want 2", got)
	}
}
