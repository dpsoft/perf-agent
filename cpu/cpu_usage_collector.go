package cpu

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sync"
	"time"
	"unsafe"

	"github.com/HdrHistogram/hdrhistogram-go"
	"github.com/cilium/ebpf/ringbuf"

	"github.com/dpsoft/perf-agent/metrics"
)

// recordReader is the part of *ringbuf.Reader the collector uses.
type recordReader interface {
	ReadInto(*ringbuf.Record) error
	Flush() error
	Close() error
}

// pmuSource reads the hardware counter totals: per process, summed over
// CPUs, and what they missed.
type pmuSource interface {
	Totals() (map[uint32]cpuPmuAcc, metrics.PMULoss, error)
}

type CPUUsageCollector struct {
	reader  recordReader
	done    chan struct{} // closed when the reader goroutine returns
	readErr error         // why the reader stopped early; read after done

	source pmuSource                       // nil when hardware counters are off
	avail  [pmuNrEvents]metrics.EventAvail // per event, whether it is counted

	mu       sync.Mutex // guards the fields below
	metrics  map[uint32]*PidMetrics
	consumed uint64 // per-process records folded in
	root     uint32 // the followed root, in follow mode
	started  time.Time
	// final is set once Stop has read the totals; they no longer change.
	final   bool
	stopped time.Time
	totals  map[uint32]cpuPmuAcc
	loss    metrics.PMULoss
}

type CpuStat struct {
	CPU       uint32
	Busy      uint64
	Total     uint64
	Timestamp uint64
}

type PidStat struct {
	TGID          uint32
	_pad0         uint32 // Alignment padding
	DeltaNs       uint64 // On-CPU time
	RunqLatencyNs uint64 // Runqueue wait time (wakeup to switch)
	Timestamp     uint64
	PrevState     uint8 // Why switched out: 0=running, 1=sleep, 2=io
	Preempt       uint8 // Was preempted?
	_pad1         [6]uint8
}

// Task state constants (must match BPF)
const (
	StateRunning         = 0 // Was running, got preempted
	StateInterruptible   = 1 // Voluntary sleep (mutex, sleep())
	StateUninterruptible = 2 // I/O wait (D state)
)

// PidMetrics holds accumulated metrics for a PID
type PidMetrics struct {
	OnCPUHist         *hdrhistogram.Histogram // Time on CPU per switch
	RunqLatencyHist   *hdrhistogram.Histogram // Time waiting in runqueue
	TotalCycles       uint64
	TotalInstructions uint64
	TotalCacheMisses  uint64
	SampleCount       uint64
	// Task state counters
	PreemptedCount uint64 // Switched out while running (preempted)
	VoluntaryCount uint64 // Voluntary sleep (interruptible)
	IOWaitCount    uint64 // I/O wait (uninterruptible/D state)
}

func NewCPUUsageCollector(objs *cpuObjects) (*CPUUsageCollector, error) {
	reader, err := ringbuf.NewReader(objs.Rb)
	if err != nil {
		return nil, fmt.Errorf("opening ring buffer reader: %w", err)
	}
	return newCollector(reader), nil
}

func newCollector(r recordReader) *CPUUsageCollector {
	return &CPUUsageCollector{reader: r, metrics: make(map[uint32]*PidMetrics)}
}

// Start runs the reader goroutine, which folds records in as they arrive
// until Stop.
func (c *CPUUsageCollector) Start() {
	c.mu.Lock()
	c.started = time.Now()
	c.mu.Unlock()
	c.done = make(chan struct{})
	go c.run()
}

func (c *CPUUsageCollector) run() {
	defer close(c.done)
	var rec ringbuf.Record
	for {
		if err := c.reader.ReadInto(&rec); err != nil {
			if !errors.Is(err, ringbuf.ErrFlushed) && !errors.Is(err, ringbuf.ErrClosed) {
				c.readErr = fmt.Errorf("PMU ring buffer read: %w", err)
			}
			return
		}
		c.handle(rec.RawSample)
	}
}

// Stop ends collection. freeze stops the producer and waits for handlers
// already past its check; their records are then in the ring. Flush makes
// the reader return everything pending and then ErrFlushed, so every record
// submitted before the freeze is folded in before the reader closes. The
// counter totals are read once, after that, and are final. Any error means
// the metrics may be incomplete: a freeze that did not confirm the producer
// stopped, a reader that stopped early on an error, or totals that could
// not be read. Collection ends either way.
func (c *CPUUsageCollector) Stop(freeze func() error) error {
	ferr := freeze()
	stopped := time.Now()
	var rerr error
	if err := c.reader.Flush(); err != nil {
		_ = c.reader.Close() // the read returns ErrClosed instead
		<-c.done
		rerr = fmt.Errorf("flush PMU ring buffer: %w", err)
	} else {
		<-c.done
		rerr = c.reader.Close()
	}
	return errors.Join(ferr, c.readErr, rerr, c.readFinalTotals(ferr != nil, stopped))
}

// readFinalTotals reads the counter totals for the last time.
func (c *CPUUsageCollector) readFinalTotals(freezeIncomplete bool, stopped time.Time) error {
	var totals map[uint32]cpuPmuAcc
	var loss metrics.PMULoss
	var err error
	if c.source != nil {
		if totals, loss, err = c.source.Totals(); err != nil {
			err = fmt.Errorf("read PMU totals: %w", err)
		}
	}
	loss.FreezeIncomplete = freezeIncomplete
	c.mu.Lock()
	c.final, c.stopped, c.totals, c.loss = true, stopped, totals, loss
	c.mu.Unlock()
	return err
}

// currentTotals is the totals a snapshot reports: the final ones after
// Stop, otherwise a read of the counts so far. Called with c.mu held.
func (c *CPUUsageCollector) currentTotals() (map[uint32]cpuPmuAcc, metrics.PMULoss, time.Duration, bool) {
	if c.source == nil {
		return nil, metrics.PMULoss{}, 0, false
	}
	if c.final {
		return c.totals, c.loss, c.stopped.Sub(c.started), true
	}
	totals, loss, err := c.source.Totals()
	if err != nil {
		log.Printf("read PMU totals: %v", err)
		return nil, metrics.PMULoss{}, 0, false
	}
	return totals, loss, time.Since(c.started), true
}

// pmuCounters states one set of totals as metrics.
func (c *CPUUsageCollector) pmuCounters(acc cpuPmuAcc, loss metrics.PMULoss, window time.Duration) *metrics.PMUCounters {
	p := metrics.BuildPMU(metrics.PMUInput{
		Avail:      c.avail,
		Raw:        acc.Raw,
		Estimate:   acc.Estimate,
		Enabled:    acc.Enabled,
		Running:    acc.Running,
		Unmeasured: acc.Unmeasured,
		Loss:       loss,
		WindowNs:   uint64(max(window, 0)),
	})
	return &p
}

// legacyHardwareCounters is the HardwareCounterStats view of p: raw counts,
// available only when cycles were measured.
func legacyHardwareCounters(p *metrics.PMUCounters) metrics.HardwareCounterStats {
	if p == nil || p.Events["cycles"].Status == metrics.PMUUnavailable {
		return metrics.HardwareCounterStats{}
	}
	return metrics.HardwareCounterStats{
		Available:    true,
		Cycles:       p.Events["cycles"].Raw,
		Instructions: p.Events["instructions"].Raw,
		CacheMisses:  p.Events["cache_misses"].Raw,
		IPC:          p.Ratios["ipc"].Value,
		MissRate:     p.Ratios["cache_misses_per_kinstr"].Value,
	}
}

func (c *CPUUsageCollector) handle(raw []byte) {
	switch len(raw) {
	case int(unsafe.Sizeof(PidStat{})):
		c.mu.Lock()
		c.recordPidStat((*PidStat)(unsafe.Pointer(&raw[0])))
		c.consumed++
		c.mu.Unlock()

	case int(unsafe.Sizeof(CpuStat{})):
		cs := (*CpuStat)(unsafe.Pointer(&raw[0]))
		if cs.Total > 0 {
			pct := float64(cs.Busy) / float64(cs.Total) * 100
			log.Printf("[CPU %d] %.2f%% busy (busy=%d, total=%d) at %s",
				cs.CPU, pct, cs.Busy, cs.Total,
				time.Unix(0, int64(cs.Timestamp)).Format(time.RFC3339Nano))
		}

	default:
		log.Printf("Unexpected ringbuf size: %d bytes (PidStat=%d, CpuStat=%d)",
			len(raw), unsafe.Sizeof(PidStat{}), unsafe.Sizeof(CpuStat{}))
	}
}

// recordPidStat folds one switch-out event into its process's metrics.
func (c *CPUUsageCollector) recordPidStat(ps *PidStat) {
	// Get or create metrics for this PID
	m, exists := c.metrics[ps.TGID]
	if !exists {
		m = &PidMetrics{
			OnCPUHist:       hdrhistogram.New(0, 1000000000000000, 3), // 0-1 hour in ns
			RunqLatencyHist: hdrhistogram.New(0, 1000000000000, 3),    // 0-1000 seconds in ns
		}
		c.metrics[ps.TGID] = m
	}

	// Record on-CPU time. 0 means the BPF side had no earlier switch on that
	// CPU to measure from (the first event per CPU), not a zero-length run.
	if ps.DeltaNs > 0 {
		if err := m.OnCPUHist.RecordValue(int64(ps.DeltaNs)); err != nil {
			log.Printf("[PID %d] Error recording on-CPU time: %v (value=%d ns = %.0f sec)",
				ps.TGID, err, ps.DeltaNs, float64(ps.DeltaNs)/1e9)
		}
	}

	// Record runqueue latency (if available)
	if ps.RunqLatencyNs > 0 {
		if err := m.RunqLatencyHist.RecordValue(int64(ps.RunqLatencyNs)); err != nil {
			log.Printf("[PID %d] Error recording runq latency: %v (value=%d ns = %.3f ms)",
				ps.TGID, err, ps.RunqLatencyNs, float64(ps.RunqLatencyNs)/1e6)
		}
	}

	m.SampleCount++

	// Track task state when switched out
	switch ps.PrevState {
	case StateRunning:
		m.PreemptedCount++
	case StateInterruptible:
		m.VoluntaryCount++
	case StateUninterruptible:
		m.IOWaitCount++
	}
}

// GetMetrics returns the metrics for a specific PID
func (c *CPUUsageCollector) GetMetrics(pid uint32) *PidMetrics {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.metrics[pid]
}

// GetAllMetrics returns all PID metrics
func (c *CPUUsageCollector) GetAllMetrics() map[uint32]*PidMetrics {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.metrics)
}

// PrintMetricsRootFirst prints a targeted capture's per-PID blocks with
// root first and the rest in PID order: in follow mode a targeted capture
// holds the root and every followed descendant.
func (c *CPUUsageCollector) PrintMetricsRootFirst(root uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	metrics := c.metrics
	if len(metrics) == 0 {
		fmt.Println("\nNo PMU metrics collected")
		return
	}
	pids := slices.Sorted(maps.Keys(metrics))
	if i := slices.Index(pids, root); i > 0 {
		pids = append(append([]uint32{root}, pids[:i]...), pids[i+1:]...)
	}
	for _, pid := range pids {
		fmt.Printf("\n=== PMU Metrics (PID: %d) ===\n", pid)
		printSinglePIDMetrics(metrics[pid])
	}
}

// PrintMetrics prints PMU metrics
// systemWide: true for system-wide mode, false for targeted PID mode
// perPID: true to show per-PID breakdown in system-wide mode
func (c *CPUUsageCollector) PrintMetrics(systemWide bool, perPID bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	metrics := c.metrics

	if len(metrics) == 0 {
		fmt.Println("\nNo PMU metrics collected")
		return
	}

	if !systemWide {
		// Targeted mode (single PID)
		for pid, m := range metrics {
			fmt.Printf("\n=== PMU Metrics (PID: %d) ===\n", pid)
			printSinglePIDMetrics(m)
		}
		return
	}

	if perPID {
		// System-wide with per-PID breakdown
		fmt.Printf("\n=== PMU Metrics (System-Wide, Per-PID) ===\n")
		fmt.Printf("Profiled %d processes\n", len(metrics))
		for pid, m := range metrics {
			fmt.Printf("\n--- PID %d ---\n", pid)
			printSinglePIDMetrics(m)
		}
	} else {
		// System-wide aggregate (default)
		fmt.Printf("\n=== PMU Metrics (System-Wide) ===\n")
		printAggregateMetrics(metrics)
	}
}

// printSinglePIDMetrics prints metrics for a single PID
func printSinglePIDMetrics(m *PidMetrics) {
	fmt.Printf("Samples: %d\n", m.SampleCount)

	// On-CPU time histogram stats
	hist := m.OnCPUHist
	fmt.Printf("\nOn-CPU Time (time slice per context switch):\n")
	fmt.Printf("  Min:    %.3f ms\n", float64(hist.Min())/1e6)
	fmt.Printf("  Max:    %.3f ms\n", float64(hist.Max())/1e6)
	fmt.Printf("  Mean:   %.3f ms\n", hist.Mean()/1e6)
	fmt.Printf("  P50:    %.3f ms\n", float64(hist.ValueAtQuantile(50.0))/1e6)
	fmt.Printf("  P95:    %.3f ms\n", float64(hist.ValueAtQuantile(95.0))/1e6)
	fmt.Printf("  P99:    %.3f ms\n", float64(hist.ValueAtQuantile(99.0))/1e6)
	fmt.Printf("  P99.9:  %.3f ms\n", float64(hist.ValueAtQuantile(99.9))/1e6)

	// Runqueue latency histogram stats
	runqHist := m.RunqLatencyHist
	if runqHist.TotalCount() > 0 {
		fmt.Printf("\nRunqueue Latency (time waiting for CPU):\n")
		fmt.Printf("  Min:    %.3f ms\n", float64(runqHist.Min())/1e6)
		fmt.Printf("  Max:    %.3f ms\n", float64(runqHist.Max())/1e6)
		fmt.Printf("  Mean:   %.3f ms\n", runqHist.Mean()/1e6)
		fmt.Printf("  P50:    %.3f ms\n", float64(runqHist.ValueAtQuantile(50.0))/1e6)
		fmt.Printf("  P95:    %.3f ms\n", float64(runqHist.ValueAtQuantile(95.0))/1e6)
		fmt.Printf("  P99:    %.3f ms\n", float64(runqHist.ValueAtQuantile(99.0))/1e6)
		fmt.Printf("  P99.9:  %.3f ms\n", float64(runqHist.ValueAtQuantile(99.9))/1e6)
	}

	// Context switch reasons
	totalSwitches := m.PreemptedCount + m.VoluntaryCount + m.IOWaitCount
	if totalSwitches > 0 {
		fmt.Printf("\nContext Switch Reasons:\n")
		fmt.Printf("  Preempted (running):     %.1f%%  (%d times)\n",
			float64(m.PreemptedCount)/float64(totalSwitches)*100, m.PreemptedCount)
		fmt.Printf("  Voluntary (sleep/mutex): %.1f%%  (%d times)\n",
			float64(m.VoluntaryCount)/float64(totalSwitches)*100, m.VoluntaryCount)
		fmt.Printf("  I/O Wait (D state):      %.1f%%  (%d times)\n",
			float64(m.IOWaitCount)/float64(totalSwitches)*100, m.IOWaitCount)
	}

	// Hardware counters
	if m.TotalCycles > 0 || m.TotalInstructions > 0 {
		fmt.Printf("\nHardware Counters:\n")
		fmt.Printf("  Total Cycles:       %d\n", m.TotalCycles)
		fmt.Printf("  Total Instructions: %d\n", m.TotalInstructions)
		fmt.Printf("  Total Cache Misses: %d\n", m.TotalCacheMisses)

		if m.TotalCycles > 0 {
			ipc := float64(m.TotalInstructions) / float64(m.TotalCycles)
			fmt.Printf("  IPC (Instr/Cycle):  %.3f\n", ipc)
		}
		if m.TotalInstructions > 0 {
			missRate := float64(m.TotalCacheMisses) / float64(m.TotalInstructions) * 1000
			fmt.Printf("  Cache Misses/1K Instr: %.3f\n", missRate)
		}
	} else {
		fmt.Printf("\nHardware Counters: not available\n")
	}
}

// printAggregateMetrics prints aggregated metrics for system-wide mode
func printAggregateMetrics(metricsMap map[uint32]*PidMetrics) {
	var totalSamples uint64
	var totalCycles, totalInstructions, totalCacheMisses uint64
	var totalPreempted, totalVoluntary, totalIOWait uint64

	// Aggregate histograms for latency metrics
	aggOnCPUHist := hdrhistogram.New(0, 1000000000000000, 3)
	aggRunqHist := hdrhistogram.New(0, 1000000000000, 3)

	for _, m := range metricsMap {
		totalSamples += m.SampleCount
		totalCycles += m.TotalCycles
		totalInstructions += m.TotalInstructions
		totalCacheMisses += m.TotalCacheMisses
		totalPreempted += m.PreemptedCount
		totalVoluntary += m.VoluntaryCount
		totalIOWait += m.IOWaitCount

		// Merge histograms
		aggOnCPUHist.Merge(m.OnCPUHist)
		aggRunqHist.Merge(m.RunqLatencyHist)
	}

	fmt.Printf("\nPerformance counter stats for 'system wide':\n\n")
	fmt.Printf("  Processes profiled:     %d\n", len(metricsMap))
	fmt.Printf("  Total samples:          %d\n", totalSamples)

	// On-CPU time histogram stats
	if aggOnCPUHist.TotalCount() > 0 {
		fmt.Printf("\nOn-CPU Time (time slice per context switch):\n")
		fmt.Printf("  Min:    %.3f ms\n", float64(aggOnCPUHist.Min())/1e6)
		fmt.Printf("  Max:    %.3f ms\n", float64(aggOnCPUHist.Max())/1e6)
		fmt.Printf("  Mean:   %.3f ms\n", aggOnCPUHist.Mean()/1e6)
		fmt.Printf("  P50:    %.3f ms\n", float64(aggOnCPUHist.ValueAtQuantile(50.0))/1e6)
		fmt.Printf("  P95:    %.3f ms\n", float64(aggOnCPUHist.ValueAtQuantile(95.0))/1e6)
		fmt.Printf("  P99:    %.3f ms\n", float64(aggOnCPUHist.ValueAtQuantile(99.0))/1e6)
		fmt.Printf("  P99.9:  %.3f ms\n", float64(aggOnCPUHist.ValueAtQuantile(99.9))/1e6)
	}

	// Runqueue latency histogram stats
	if aggRunqHist.TotalCount() > 0 {
		fmt.Printf("\nRunqueue Latency (time waiting for CPU):\n")
		fmt.Printf("  Min:    %.3f ms\n", float64(aggRunqHist.Min())/1e6)
		fmt.Printf("  Max:    %.3f ms\n", float64(aggRunqHist.Max())/1e6)
		fmt.Printf("  Mean:   %.3f ms\n", aggRunqHist.Mean()/1e6)
		fmt.Printf("  P50:    %.3f ms\n", float64(aggRunqHist.ValueAtQuantile(50.0))/1e6)
		fmt.Printf("  P95:    %.3f ms\n", float64(aggRunqHist.ValueAtQuantile(95.0))/1e6)
		fmt.Printf("  P99:    %.3f ms\n", float64(aggRunqHist.ValueAtQuantile(99.0))/1e6)
		fmt.Printf("  P99.9:  %.3f ms\n", float64(aggRunqHist.ValueAtQuantile(99.9))/1e6)
	}

	// Context switch reasons
	totalSwitches := totalPreempted + totalVoluntary + totalIOWait
	if totalSwitches > 0 {
		fmt.Printf("\nContext Switch Reasons (aggregate):\n")
		fmt.Printf("  Preempted (running):     %.1f%%  (%d times)\n",
			float64(totalPreempted)/float64(totalSwitches)*100, totalPreempted)
		fmt.Printf("  Voluntary (sleep/mutex): %.1f%%  (%d times)\n",
			float64(totalVoluntary)/float64(totalSwitches)*100, totalVoluntary)
		fmt.Printf("  I/O Wait (D state):      %.1f%%  (%d times)\n",
			float64(totalIOWait)/float64(totalSwitches)*100, totalIOWait)
	}

	fmt.Printf("\nHardware Counters:\n")
	fmt.Printf("  Total Cycles:           %d\n", totalCycles)
	fmt.Printf("  Total Instructions:     %d\n", totalInstructions)
	fmt.Printf("  Total Cache Misses:     %d\n", totalCacheMisses)

	if totalCycles > 0 {
		ipc := float64(totalInstructions) / float64(totalCycles)
		fmt.Printf("  IPC (Instr/Cycle):      %.2f\n", ipc)
	}
	if totalInstructions > 0 {
		missRate := float64(totalCacheMisses) / float64(totalInstructions) * 1000
		fmt.Printf("  Cache Misses/1K Instr:  %.2f\n", missRate)
	}
}

// GetSnapshot returns a metrics snapshot for export.
func (c *CPUUsageCollector) GetSnapshot(systemWide bool) *metrics.MetricsSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	snapshot := metrics.NewMetricsSnapshot(systemWide)
	snapshot.Root = c.root
	totals, loss, window, counted := c.currentTotals()

	for pid, m := range c.metrics {
		pm := &metrics.ProcessMetrics{
			PID:         pid,
			SampleCount: m.SampleCount,
			OnCPUStats: metrics.LatencyStats{
				Min:   m.OnCPUHist.Min(),
				Max:   m.OnCPUHist.Max(),
				P50:   m.OnCPUHist.ValueAtQuantile(50.0),
				P95:   m.OnCPUHist.ValueAtQuantile(95.0),
				P99:   m.OnCPUHist.ValueAtQuantile(99.0),
				P999:  m.OnCPUHist.ValueAtQuantile(99.9),
				Mean:  m.OnCPUHist.Mean(),
				Count: m.OnCPUHist.TotalCount(),
			},
			RunqueueStats: metrics.LatencyStats{
				Min:   m.RunqLatencyHist.Min(),
				Max:   m.RunqLatencyHist.Max(),
				P50:   m.RunqLatencyHist.ValueAtQuantile(50.0),
				P95:   m.RunqLatencyHist.ValueAtQuantile(95.0),
				P99:   m.RunqLatencyHist.ValueAtQuantile(99.0),
				P999:  m.RunqLatencyHist.ValueAtQuantile(99.9),
				Mean:  m.RunqLatencyHist.Mean(),
				Count: m.RunqLatencyHist.TotalCount(),
			},
			ContextSwitches: metrics.ContextSwitchStats{
				PreemptedCount: m.PreemptedCount,
				VoluntaryCount: m.VoluntaryCount,
				IOWaitCount:    m.IOWaitCount,
			},
		}
		snapshot.AddProcess(pid, pm)
	}
	if !counted {
		return snapshot
	}

	var sum cpuPmuAcc
	for pid, acc := range totals {
		if _, ok := snapshot.Processes[pid]; !ok {
			snapshot.AddProcess(pid, &metrics.ProcessMetrics{PID: pid})
		}
		for e := range pmuNrEvents {
			sum.Raw[e] += acc.Raw[e]
			sum.Estimate[e] += acc.Estimate[e]
			sum.Enabled[e] += acc.Enabled[e]
			sum.Running[e] += acc.Running[e]
			sum.Unmeasured[e] += acc.Unmeasured[e]
		}
	}
	for pid, pm := range snapshot.Processes {
		pm.PMU = c.pmuCounters(totals[pid], loss, window)
		pm.HardwareCounters = legacyHardwareCounters(pm.PMU)
	}
	snapshot.Admitted = c.pmuCounters(sum, loss, window)
	return snapshot
}

// ExportMetrics exports metrics using the provided exporters.
func (c *CPUUsageCollector) ExportMetrics(ctx context.Context, systemWide bool, exporters ...metrics.Exporter) error {
	snapshot := c.GetSnapshot(systemWide)

	var lastErr error
	for _, exp := range exporters {
		if err := exp.Export(ctx, snapshot); err != nil {
			lastErr = fmt.Errorf("exporter %s: %w", exp.Name(), err)
		}
	}

	return lastErr
}
