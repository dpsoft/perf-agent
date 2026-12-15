package gpu

import "sync"

// refLaunchCache is LaunchCache as it was before its index was replaced:
// one map from CorrelationID, and the FIFO keyed by it. The model-based
// property test runs both on the same operations and requires the same
// answers.
type refCacheEntry struct {
	launch GPUKernelLaunch
	seq    uint64
	joined bool
}
type refLaunchCache struct {
	mu       sync.Mutex
	cfg      LaunchCacheConfig
	byCorr   map[CorrelationID]refCacheEntry
	order    *orderedFIFO[CorrelationID]
	newestNs uint64
	stats    LaunchCacheStats
}

func newRefLaunchCache(cfg LaunchCacheConfig) *refLaunchCache {
	if cfg.Capacity <= 0 {
		cfg.Capacity = defaultLaunchCacheCapacity
	}
	if cfg.MaxAdvanceNs == 0 {
		cfg.MaxAdvanceNs = defaultMaxAdvanceNs
	}
	return &refLaunchCache{
		cfg:    cfg,
		byCorr: make(map[CorrelationID]refCacheEntry, cfg.Capacity),
		order:  newOrderedFIFO[CorrelationID](cfg.Capacity),
	}
}
func (c *refLaunchCache) isLiveLocked(id CorrelationID, seq uint64) bool {
	e, ok := c.byCorr[id]
	return ok && e.seq == seq
}
func (c *refLaunchCache) Put(l GPUKernelLaunch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observeTimestampLocked(l.TimeNs)
	seq := c.order.insert(l.Correlation)
	if _, exists := c.byCorr[l.Correlation]; exists {
		c.stats.Replaced++
	}
	c.byCorr[l.Correlation] = refCacheEntry{launch: l, seq: seq}
	c.evictLocked()
}
func (c *refLaunchCache) observeTimestampLocked(timeNs uint64) {
	if timeNs <= c.newestNs {
		return
	}
	if c.newestNs != 0 && timeNs-c.newestNs > c.cfg.MaxAdvanceNs {
		c.stats.AnomalousTimestamp++
		return
	}
	c.newestNs = timeNs
}
func (c *refLaunchCache) Get(id CorrelationID) (GPUKernelLaunch, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.byCorr[id]
	if !ok {
		return GPUKernelLaunch{}, false
	}
	if !e.joined {
		e.joined = true
		c.byCorr[id] = e
	}
	return e.launch, true
}
func (c *refLaunchCache) MarkJoined(id CorrelationID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.byCorr[id]; ok && !e.joined {
		e.joined = true
		c.byCorr[id] = e
	}
}
func (c *refLaunchCache) Entries() []GPUKernelLaunch {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]GPUKernelLaunch, 0, len(c.byCorr))
	for _, e := range c.byCorr {
		out = append(out, e.launch)
	}
	return out
}
func (c *refLaunchCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.byCorr)
}
func (c *refLaunchCache) Stats() LaunchCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Live = len(c.byCorr)
	s.Capacity = c.cfg.Capacity
	return s
}
func (c *refLaunchCache) evictLocked() {
	if c.cfg.HorizonNs > 0 {
		for {
			id, ok := c.order.peekOldestLive(c.isLiveLocked)
			if !ok {
				break
			}
			cur := c.byCorr[id]
			if c.newestNs <= cur.launch.TimeNs || c.newestNs-cur.launch.TimeNs <= c.cfg.HorizonNs {
				break
			}
			c.order.evictOldestLive(c.isLiveLocked)
			delete(c.byCorr, id)
			c.stats.EvictedHorizon++
		}
	}
	for len(c.byCorr) > c.cfg.Capacity {
		if c.growLocked() {
			continue
		}
		id, ok := c.order.evictOldestLive(c.isLiveLocked)
		if !ok {
			break
		}
		if e, present := c.byCorr[id]; present && !e.joined {
			c.stats.EvictedCapacityUnjoined++
		}
		delete(c.byCorr, id)
		c.stats.EvictedCapacity++
	}
}
func (c *refLaunchCache) growLocked() bool {
	if c.cfg.Capacity >= c.cfg.MaxCapacity {
		return false
	}
	id, ok := c.order.peekOldestLive(c.isLiveLocked)
	if !ok || c.byCorr[id].joined {
		return false
	}
	c.cfg.Capacity = min(2*c.cfg.Capacity, c.cfg.MaxCapacity)
	c.stats.Grown++
	return true
}
