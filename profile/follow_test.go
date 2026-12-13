package profile

import (
	"sync"
	"testing"

	"github.com/dpsoft/perf-agent/internal/proctree"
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

func TestFPFollowerRefusedWarmDoesNotPopulate(t *testing.T) {
	g1, g2 := proctree.Gen{TGID: 7, StartNS: 1}, proctree.Gen{TGID: 7, StartNS: 2}
	cur := g2 // the kernel already has the newer lifetime
	owners := proctree.NewOwners(func(uint32) (proctree.Gen, bool, error) { return cur, true, nil })
	cache := &fakeCache{}
	f := newFPFollower(cache, owners)

	if err := f.Added(proctree.Member{Gen: g1}); err != nil {
		t.Fatalf("a stale Added is not a failure: %v", err)
	}
	if err := f.Exec(proctree.Member{Gen: g1, ExecRev: 1}); err != nil {
		t.Fatalf("a stale Exec is not a failure: %v", err)
	}
	if len(cache.warmed) != 0 {
		t.Fatalf("a stale generation warmed the cache %d time(s)", len(cache.warmed))
	}

	if err := f.Added(proctree.Member{Gen: g2}); err != nil {
		t.Fatal(err)
	}
	if len(cache.warmed) != 1 {
		t.Fatalf("the current generation warmed %d time(s), want 1", len(cache.warmed))
	}
	if err := f.Removed(g1); err != nil || len(cache.invalidated) != 0 {
		t.Fatalf("removing a stale generation touched the cache: err %v invalidated %v", err, cache.invalidated)
	}
	if err := f.Removed(g2); err != nil || len(cache.invalidated) != 1 {
		t.Fatalf("removing the owner: err %v invalidated %v, want one invalidation", err, cache.invalidated)
	}
	if f.Signal() != proctree.SignalLabels {
		t.Fatalf("signal %q", f.Signal())
	}
}
