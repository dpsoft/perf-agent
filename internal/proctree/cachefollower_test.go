package proctree

import (
	"sync"
	"testing"
)

type fakeCache struct {
	mu          sync.Mutex
	warmed      []uint32
	invalidated []uint32
}

func (f *fakeCache) Warm(pid uint32) int {
	f.mu.Lock()
	f.warmed = append(f.warmed, pid)
	f.mu.Unlock()
	return 0
}

func (f *fakeCache) Invalidate(pid uint32) {
	f.mu.Lock()
	f.invalidated = append(f.invalidated, pid)
	f.mu.Unlock()
}

func TestCacheFollowerRefusedWarmDoesNotPopulate(t *testing.T) {
	g1, g2 := Gen{TGID: 7, StartNS: 1}, Gen{TGID: 7, StartNS: 2}
	cur := g2 // the kernel already has the newer lifetime
	owners := NewOwners(func(uint32) (Gen, bool, error) { return cur, true, nil })
	cache := &fakeCache{}
	f := NewCacheFollower(cache, owners)

	if err := f.Added(Member{Gen: g1}); err != nil {
		t.Fatalf("a stale Added is not a failure: %v", err)
	}
	if err := f.Exec(Member{Gen: g1, ExecRev: 1}); err != nil {
		t.Fatalf("a stale Exec is not a failure: %v", err)
	}
	if len(cache.warmed) != 0 {
		t.Fatalf("a stale generation warmed the cache %d time(s)", len(cache.warmed))
	}

	if err := f.Added(Member{Gen: g2}); err != nil {
		t.Fatal(err)
	}
	if len(cache.warmed) != 1 {
		t.Fatalf("the current generation warmed %d time(s), want 1", len(cache.warmed))
	}
	if err := f.Removed(g1); err != nil || len(cache.invalidated) != 0 {
		t.Fatalf("removing a stale generation touched the cache: err %v invalidated %v", err, cache.invalidated)
	}
	// The profilers symbolize at Collect, after the capture: an exited
	// process keeps its cached mappings until its PID changes hands.
	if err := f.Removed(g2); err != nil || len(cache.invalidated) != 0 {
		t.Fatalf("removing the owner invalidated its cache before collect: err %v invalidated %v", err, cache.invalidated)
	}
	if f.Signal() != SignalLabels {
		t.Fatalf("signal %q", f.Signal())
	}
}

// A PID retired with its cache kept is invalidated before a new generation
// warms it: Warm does not refresh an existing entry.
func TestCacheFollowerInvalidatesARetiredPIDBeforeANewOwnerWarms(t *testing.T) {
	g1, g2 := Gen{TGID: 7, StartNS: 100}, Gen{TGID: 7, StartNS: 200}
	cur := g1
	o := NewOwners(func(uint32) (Gen, bool, error) { return cur, true, nil })
	cache := &fakeCache{}
	f := NewCacheFollower(cache, o)
	if err := f.Added(Member{Gen: g1}); err != nil {
		t.Fatal(err)
	}
	if err := f.Removed(g1); err != nil || len(cache.invalidated) != 0 {
		t.Fatalf("retire: err %v invalidated %v", err, cache.invalidated)
	}
	cur = g2
	if err := f.Added(Member{Gen: g2}); err != nil {
		t.Fatal(err)
	}
	if len(cache.invalidated) != 1 || len(cache.warmed) != 2 {
		t.Fatalf("new owner: invalidated %v warmed %v, want one invalidation before the second warm", cache.invalidated, cache.warmed)
	}
}
