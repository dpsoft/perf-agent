package ehmaps

import (
	"testing"
	"time"

	"github.com/cilium/ebpf/rlimit"
)

// A release that has decided it held the last reference must not evict a
// table that a new holder acquired in the meantime: the acquisition either
// precedes the decision (no eviction) or follows the eviction (recompile).
func TestReleaseCannotEvictUnderANewAcquire(t *testing.T) {
	requireBPFCaps(t)
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("rlimit: %v", err)
	}
	cfi, cfiLen, pidMaps, pidMapLen := newTestMaps(t)
	defer closeAll(cfi, cfiLen, pidMaps, pidMapLen)
	s := NewTableStore(cfi, cfiLen)
	const bin = "../ehcompile/testdata/hello"
	a, b := s.NewLease(), s.NewLease()
	tid, _, err := s.AcquireBinaryAs(bin, "", a)
	if err != nil {
		t.Fatalf("acquire a: %v", err)
	}

	bDone := make(chan error, 1)
	defer func(f func()) { afterReleaseDecision = f }(afterReleaseDecision)
	afterReleaseDecision = func() {
		go func() {
			_, _, err := s.AcquireBinaryAs(bin, "", b)
			bDone <- err
		}()
		select { // give b every chance to slip in before the eviction
		case err := <-bDone:
			bDone <- err
		case <-time.After(200 * time.Millisecond):
		}
	}
	if err := s.ReleaseBinaryAs(tid, a); err != nil {
		t.Fatalf("release a: %v", err)
	}
	if err := <-bDone; err != nil {
		t.Fatalf("acquire b: %v", err)
	}
	var innerID uint32
	if err := cfi.Lookup(tid, &innerID); err != nil {
		t.Fatalf("b holds table %#x but it is not in cfi_rules: %v", tid, err)
	}
	var n uint32
	if err := cfiLen.Lookup(tid, &n); err != nil || n == 0 {
		t.Fatalf("b holds table %#x but its length is missing: %v", tid, err)
	}
}
