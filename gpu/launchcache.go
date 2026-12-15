package gpu

import "sync"

// LaunchCacheConfig bounds the cache two ways. Capacity caps memory; HorizonNs
// caps how far back an attribution can reach.
//
// HorizonNs is the load-bearing tunable for PC sampling: samples arrive
// asynchronously, sometimes seconds after the launch that produced them, and a
// launch evicted before its samples land makes those samples unattributable.
// Too small silently loses attribution; too large costs memory. Zero disables
// horizon eviction and leaves only the capacity bound.
type LaunchCacheConfig struct {
	Capacity  int
	HorizonNs uint64

	// MaxCapacity lets the cache grow past Capacity rather than evict a
	// launch whose execution has not joined it yet. The cache doubles each
	// time the oldest launch is still waiting, up to MaxCapacity. A launch
	// waits for as long as the producer takes to report its execution plus
	// the time to the next Snapshot, so at a high launch rate the waiting
	// launches alone can outnumber Capacity. Zero, or anything not above
	// Capacity, keeps the cache at Capacity.
	MaxCapacity int

	// MaxAdvanceNs bounds how far a single Put may advance the cache's
	// observed-time horizon anchor (newestNs) in one step. Timestamps arrive
	// out of order and asynchronously from potentially multiple producers;
	// without a clamp, one corrupt sample (clock-domain bug, overflow, bad
	// backend) can push the anchor far enough forward to evict every other
	// live entry at once, which defeats the entire purpose of a horizon meant
	// to survive late arrival. A Put whose TimeNs would advance the anchor by
	// more than MaxAdvanceNs is treated as anomalous: the launch is still
	// stored (no data is dropped), the anchor does not advance, and
	// LaunchCacheStats.AnomalousTimestamp is incremented instead.
	//
	// Zero means "use the default" (defaultMaxAdvanceNs, 60s): the callers
	// exposed to this hazard are exactly the ones who set HorizonNs, so the
	// guard must be on unless a caller explicitly turns it off. A caller who
	// genuinely wants unclamped advance sets MaxAdvanceNs to math.MaxUint64.
	MaxAdvanceNs uint64
}

// LaunchCacheStats reports what the cache holds and what it dropped. Every
// eviction path is counted: a cache that loses attributions silently is
// indistinguishable from a correlation bug.
type LaunchCacheStats struct {
	Live int `json:"live"`
	// Capacity is the bound in force now: Capacity from the config, or more
	// once the cache has grown. Grown counts the doublings.
	Capacity int    `json:"capacity"`
	Grown    uint64 `json:"grown,omitempty"`

	// EvictedCapacity is every eviction at the capacity bound, and on a long
	// run it is mostly a NON-EVENT: a bounded LRU reaching its bound is what
	// the bound is for, and an entry evicted after its execution already
	// joined cost nothing at all.
	//
	// EvictedCapacityUnjoined is the subset that actually lost an
	// attribution -- launches evicted before any execution found them. It is
	// always <= EvictedCapacity, and it is the one worth raising an anomaly
	// about. Their executions reach the profile as unmatched GPU time with no
	// CPU stack.
	EvictedCapacity         uint64 `json:"evicted_capacity,omitempty"`
	EvictedCapacityUnjoined uint64 `json:"evicted_capacity_unjoined,omitempty"`
	EvictedHorizon          uint64 `json:"evicted_horizon,omitempty"`
	Replaced                uint64 `json:"replaced,omitempty"`
	AnomalousTimestamp      uint64 `json:"anomalous_timestamp,omitempty"`
}

const defaultLaunchCacheCapacity = 65536

// DefaultLaunchCacheMaxCapacity is the ceiling the profilers let the launch
// cache grow to: sixteen times the default capacity. At about 256k launches a
// second the launches waiting for their execution reach several hundred
// thousand; a cache this size holds them, and it is only reached by a
// workload that needs it.
const DefaultLaunchCacheMaxCapacity = 16 * defaultLaunchCacheCapacity

// defaultMaxAdvanceNs bounds how far one Put may move the horizon anchor when
// the caller has not chosen a bound (LaunchCacheConfig.MaxAdvanceNs == 0). A
// corrupt or out-of-range timestamp would otherwise push every live entry
// past the horizon in a single call.
const defaultMaxAdvanceNs = 60 * 1e9 // 60s

// cacheEntry is a stored launch tagged with the Put sequence number that
// produced it, so a stale order position (superseded by a later replace) can
// be told apart from the entry currently live for that correlation ID. The
// horizon anchor is the launch's own TimeNs (cacheEntry.launch.TimeNs) - a
// single scalar, already O(1) to read - so unlike Timeline.pending (whose
// value is a slice needing its own tracked anchor; see pendingSamples),
// cacheEntry does not need a separate anchor field.
type cacheEntry struct {
	launch GPUKernelLaunch
	seq    uint64
	// joined records that an execution has already found this launch.
	//
	// It exists to make eviction legible. Get does not delete -- the cache
	// serves repeated correlations -- so a launch stays live long after it has
	// done its job, and capacity eviction reaches it eventually on any run
	// with more than Capacity launches. Without this flag the two eviction
	// outcomes are indistinguishable:
	//
	//	evicted AFTER joining   free. The entry had already been used.
	//	evicted BEFORE joining  a lost attribution: its execution can no
	//	                        longer find it, and that GPU time reaches the
	//	                        profile with no CPU stack.
	//
	// Reporting the first as the second is what made the capacity anomaly fire
	// on healthy runs (issue #137).
	joined bool
	// matchedEpoch is the match epoch this launch was last counted in; see
	// LaunchCache.beginMatchEpoch.
	matchedEpoch uint64
}

// LaunchCache is a bounded FIFO of recent launches indexed by correlation ID.
// The correlation carries the producing process (see CorrelationID), so the
// index is process-qualified: two processes reusing the same vendor value -
// the norm system-wide, since vendor counters restart per process - occupy
// two entries and neither can be handed out for the other's execution.
// Put and Get are O(1) amortized. It replaces the unbounded slice plus linear
// scan the earlier prototype used, which was quadratic at snapshot time.
//
// Entries live in a slab, indexed by corrIndex: a window per process for the
// correlation values vendors count up, so the common lookup hashes nothing.
// The FIFO holds slab slots, and a slot is live for the sequence number its
// entry carries; a free slot carries zero, which no position has.
//
// Put and Get do not deep-copy. A GPUKernelLaunch's LaunchContext.CPUStack
// slice and Tags map are stored, and later returned, by reference: the value
// Get returns shares backing arrays with the cache's own copy. This is the
// ingestion hot path, so callers must treat both the value passed to Put
// (after the call) and the value returned by Get as read-only rather than
// pay for a per-launch clone.
type LaunchCache struct {
	mu       sync.Mutex
	cfg      LaunchCacheConfig
	slab     []cacheEntry
	free     []int32
	live     int
	index    corrIndex
	order    *orderedFIFO[int32]
	newestNs uint64
	stats    LaunchCacheStats

	// matchEpoch numbers the snapshot counting distinct matched launches,
	// and evictedMatched holds the correlations it counted whose entry has
	// since gone, so a correlation is counted once per epoch even if its
	// launch is evicted and put again while the snapshot runs.
	matchEpoch     uint64
	evictedMatched map[CorrelationID]struct{}
}

func NewLaunchCache(cfg LaunchCacheConfig) *LaunchCache {
	if cfg.Capacity <= 0 {
		cfg.Capacity = defaultLaunchCacheCapacity
	}
	if cfg.MaxAdvanceNs == 0 {
		cfg.MaxAdvanceNs = defaultMaxAdvanceNs
	}
	return &LaunchCache{
		cfg:            cfg,
		slab:           make([]cacheEntry, 0, cfg.Capacity),
		index:          newCorrIndex(),
		order:          newOrderedFIFO[int32](cfg.Capacity),
		evictedMatched: map[CorrelationID]struct{}{},
	}
}

// isLiveLocked answers orderedFIFO's isLive callback: a position is live
// only if its slot still holds the entry stamped with exactly seq. The
// caller must hold c.mu.
func (c *LaunchCache) isLiveLocked(slot int32, seq uint64) bool {
	return c.slab[slot].seq == seq
}

// allocLocked returns a free slab slot. The caller must hold c.mu.
func (c *LaunchCache) allocLocked() int32 {
	if n := len(c.free); n > 0 {
		slot := c.free[n-1]
		c.free = c.free[:n-1]
		return slot
	}
	c.slab = append(c.slab, cacheEntry{})
	return int32(len(c.slab) - 1) //nolint:gosec // bounded by MaxCapacity
}

// removeLocked forgets the entry in slot. Clearing it drops its references
// and marks it free. The caller must hold c.mu.
func (c *LaunchCache) removeLocked(slot int32) {
	if e := &c.slab[slot]; c.matchEpoch != 0 && e.matchedEpoch == c.matchEpoch {
		c.evictedMatched[e.launch.Correlation] = struct{}{}
	}
	c.index.del(c.slab[slot].launch.Correlation)
	c.slab[slot] = cacheEntry{}
	c.free = append(c.free, slot)
	c.live--
}

// Put inserts or replaces the launch for its correlation ID. A repeated
// correlation ID takes the newer launch without growing the cache: see the
// LaunchCache doc comment for the aliasing contract.
func (c *LaunchCache) Put(l GPUKernelLaunch) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.observeTimestampLocked(l.TimeNs)

	slot, exists := c.index.get(l.Correlation)
	var matchedEpoch uint64
	if exists {
		c.stats.Replaced++
		// The correlation was already counted this epoch if its previous
		// launch was: matches are counted per correlation.
		matchedEpoch = c.slab[slot].matchedEpoch
	} else {
		slot = c.allocLocked()
		c.index.set(l.Correlation, slot)
		c.live++
	}
	c.slab[slot] = cacheEntry{launch: l, seq: c.order.insert(slot), matchedEpoch: matchedEpoch}
	c.evictLocked()
}

// observeTimestampLocked advances the horizon anchor (newestNs) to l's
// timestamp, unless that would be an anomalous jump larger than
// MaxAdvanceNs, in which case the anchor is left alone and the anomaly is
// counted. NewLaunchCache guarantees MaxAdvanceNs is never zero (it defaults
// to defaultMaxAdvanceNs), so the only way to see unclamped advance here is
// the explicit math.MaxUint64 opt-out, against which no real jump can ever
// compare greater. The anchor is observed time, not wall-clock: wall-clock is
// wrong for replay and out-of-order input. The caller must hold c.mu.
func (c *LaunchCache) observeTimestampLocked(timeNs uint64) {
	if timeNs <= c.newestNs {
		return
	}
	if c.newestNs != 0 && timeNs-c.newestNs > c.cfg.MaxAdvanceNs {
		c.stats.AnomalousTimestamp++
		return
	}
	c.newestNs = timeNs
}

// Get returns the launch stored for id, if any. A miss is reported as
// (zero value, false), never fabricated. See the LaunchCache doc comment for
// the aliasing contract on the returned value.
func (c *LaunchCache) Get(id CorrelationID) (GPUKernelLaunch, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	slot, ok := c.index.get(id)
	if !ok {
		return GPUKernelLaunch{}, false
	}
	e := &c.slab[slot]
	// A successful Get IS the join: this is the exact-correlation path, and
	// the caller uses what it returns. Marking here rather than asking the
	// caller to call back keeps the flag true by construction -- a join that
	// forgot to report itself would make its own eviction look like a loss.
	e.joined = true
	return e.launch, true
}

// MarkJoined records that a launch was joined through a path that does not go
// through Get.
//
// The heuristic join is that path: it scans Entries() for a candidate rather
// than looking one up by correlation, so nothing tells the cache which entry
// it settled on. Without this call every heuristic join would leave its launch
// looking unjoined, and its eventual eviction would be counted as a lost
// attribution that had in fact been attributed.
//
// A correlation the cache no longer holds is not an error: the entry may have
// been evicted between the scan and here, and the join still happened -- it
// used the copy Entries returned.
func (c *LaunchCache) MarkJoined(id CorrelationID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot, ok := c.index.get(id); ok {
		c.slab[slot].joined = true
	}
}

// beginMatchEpoch starts counting distinct matched correlations afresh, for
// one Timeline.Snapshot. Snapshots are serialized, so one epoch is open at
// a time.
func (c *LaunchCache) beginMatchEpoch() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.matchEpoch++
	clear(c.evictedMatched)
}

// countMatchLocked reports whether the launch in slot is the first match of
// its correlation in this epoch, and records it. The caller must hold c.mu.
func (c *LaunchCache) countMatchLocked(slot int32) bool {
	e := &c.slab[slot]
	if e.matchedEpoch == c.matchEpoch {
		return false
	}
	e.matchedEpoch = c.matchEpoch
	_, counted := c.evictedMatched[e.launch.Correlation]
	return !counted
}

// getMatched is Get for Timeline.Snapshot: it also reports whether this is
// the first match of id in the current match epoch.
func (c *LaunchCache) getMatched(id CorrelationID) (GPUKernelLaunch, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	slot, ok := c.index.get(id)
	if !ok {
		return GPUKernelLaunch{}, false, false
	}
	e := &c.slab[slot]
	e.joined = true
	return e.launch, true, c.countMatchLocked(slot)
}

// markJoinedMatched is MarkJoined for Timeline.Snapshot: it also reports
// whether this is the first match of id in the current match epoch. A
// correlation the cache no longer holds was still matched, from the copy
// Entries returned, and is counted once.
func (c *LaunchCache) markJoinedMatched(id CorrelationID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot, ok := c.index.get(id); ok {
		c.slab[slot].joined = true
		return c.countMatchLocked(slot)
	}
	if _, counted := c.evictedMatched[id]; counted {
		return false
	}
	c.evictedMatched[id] = struct{}{}
	return true
}

// Entries returns a snapshot of the launches currently live in the cache, in
// no particular order. It exists for the heuristic join (Timeline), which
// must consider more than one candidate launch: Get alone can only answer
// "what is stored for this exact correlation ID." Because the cache is
// bounded, scanning Entries costs at most O(capacity), not O(every launch
// ever seen) - the quadratic behaviour this cache exists to remove. See the
// LaunchCache doc comment for the aliasing contract on the returned values.
func (c *LaunchCache) Entries() []GPUKernelLaunch {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]GPUKernelLaunch, 0, c.live)
	for i := range c.slab {
		if c.slab[i].seq != 0 {
			out = append(out, c.slab[i].launch)
		}
	}
	return out
}

func (c *LaunchCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live
}

func (c *LaunchCache) Stats() LaunchCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Live = c.live
	s.Capacity = c.cfg.Capacity
	return s
}

// evictLocked drops entries past the horizon first, then past capacity. The
// caller must hold c.mu.
func (c *LaunchCache) evictLocked() {
	if c.cfg.HorizonNs > 0 {
		for {
			slot, ok := c.order.peekOldestLive(c.isLiveLocked)
			if !ok {
				break
			}
			cur := &c.slab[slot] // live: peekOldestLive just confirmed it
			if c.newestNs <= cur.launch.TimeNs || c.newestNs-cur.launch.TimeNs <= c.cfg.HorizonNs {
				break
			}
			c.order.evictOldestLive(c.isLiveLocked)
			c.removeLocked(slot)
			c.stats.EvictedHorizon++
		}
	}
	for c.live > c.cfg.Capacity {
		if c.growLocked() {
			continue
		}
		slot, ok := c.order.evictOldestLive(c.isLiveLocked)
		if !ok {
			break
		}
		// Read BEFORE the removal: the entry is what says whether this
		// eviction cost anything.
		if !c.slab[slot].joined {
			c.stats.EvictedCapacityUnjoined++
		}
		c.removeLocked(slot)
		c.stats.EvictedCapacity++
	}
}

// growLocked doubles the capacity, up to MaxCapacity, when the launch next in
// line for eviction is still waiting for its execution. It reports whether it
// grew. The caller must hold c.mu.
func (c *LaunchCache) growLocked() bool {
	if c.cfg.Capacity >= c.cfg.MaxCapacity {
		return false
	}
	slot, ok := c.order.peekOldestLive(c.isLiveLocked)
	if !ok || c.slab[slot].joined {
		return false
	}
	c.cfg.Capacity = min(2*c.cfg.Capacity, c.cfg.MaxCapacity)
	c.stats.Grown++
	return true
}
