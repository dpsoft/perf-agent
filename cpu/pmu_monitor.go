package cpu

import (
	"context"
	"fmt"
	"log"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"golang.org/x/sys/unix"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/metrics"
)

// PMUMonitor handles PMU hardware counter monitoring
type PMUMonitor struct {
	objs      *cpuObjects
	hwPerf    *HardwarePerfEvents
	avail     [pmuNrEvents]metrics.EventAvail // per event, whether it is counted
	tp        link.Link
	collector *CPUUsageCollector
	stop      func() error // ends collection once; later calls return the first result
}

// NewPMUMonitor creates a new PMU monitor.
//
// follow, when non-nil, is follow mode: the program admits the tracker's
// followed set, through its map, instead of pid_filter. The PMU keeps no
// PID-keyed userspace state, so it needs no subscriber.
func NewPMUMonitor(pid int, systemWide bool, cpus []uint, follow *proctree.Tracker) (*PMUMonitor, error) {
	spec, err := loadCpu()
	if err != nil {
		return nil, fmt.Errorf("load CPU spec: %w", err)
	}

	// Set system_wide variable in eBPF program
	if err := spec.Variables["system_wide"].Set(systemWide); err != nil {
		return nil, fmt.Errorf("set system_wide variable: %w", err)
	}

	var opts *ebpf.CollectionOptions
	if follow != nil {
		if err := spec.Variables["follow_mode"].Set(true); err != nil {
			return nil, fmt.Errorf("set follow_mode: %w", err)
		}
		opts = &ebpf.CollectionOptions{MapReplacements: map[string]*ebpf.Map{"followed": follow.Map()}}
	}

	cpuObjs := &cpuObjects{}
	if err := spec.LoadAndAssign(cpuObjs, opts); err != nil {
		return nil, fmt.Errorf("load CPU objects: %w", err)
	}

	// Initialize hardware perf counters
	cpuList := make([]int, len(cpus))
	for i, id := range cpus {
		cpuList[i] = int(id)
	}

	hwPerf, avail := NewHardwarePerfEvents(cpuList)
	if hwPerf == nil {
		log.Printf("Hardware perf counters unavailable (running in VM?): %s", avail[0].Reason)
	} else {
		readers := [pmuNrEvents]*ebpf.Map{
			cpuObjs.CpuCyclesReader,
			cpuObjs.CpuInstructionsReader,
			cpuObjs.CacheMissesReader,
			cpuObjs.BranchMissesReader,
		}
		if err := hwPerf.AttachToMaps(readers); err != nil {
			log.Printf("Failed to attach HW counters to maps: %v", err)
			_ = hwPerf.Close()
			hwPerf = nil
			for i := range avail {
				avail[i] = metrics.EventAvail{Name: avail[i].Name, Reason: err.Error()}
			}
		} else if err := hwPerf.EnableInBPF(cpuObjs.HwCountersEnabled); err != nil {
			log.Printf("Failed to enable HW counters in eBPF: %v", err)
		} else {
			for _, a := range avail {
				if a.Present {
					log.Printf("Hardware counter %s enabled", a.Name)
				} else {
					log.Printf("Hardware counter %s not available: %s", a.Name, a.Reason)
				}
			}
		}
	}

	tp, err := link.AttachTracing(link.TracingOptions{
		Program: cpuObjs.HandleSwitch,
	})
	if err != nil {
		if hwPerf != nil {
			_ = hwPerf.Close()
		}
		_ = cpuObjs.Close()
		return nil, fmt.Errorf("attach tp_btf sched_switch: %w", err)
	}

	collector, err := NewCPUUsageCollector(cpuObjs)
	if err != nil {
		_ = tp.Close()
		if hwPerf != nil {
			_ = hwPerf.Close()
		}
		_ = cpuObjs.Close()
		return nil, fmt.Errorf("create CPU usage collector: %w", err)
	}

	// Configure PID filter only for targeted mode; follow mode admits the
	// followed set instead.
	if !systemWide && follow == nil {
		trackValue := uint8(1)
		if err := cpuObjs.PidFilter.Update(uint32(pid), &trackValue, ebpf.UpdateAny); err != nil {
			_ = tp.Close()
			if hwPerf != nil {
				_ = hwPerf.Close()
			}
			_ = cpuObjs.Close()
			return nil, fmt.Errorf("configure PID filter: %w", err)
		}
	}

	monitor := &PMUMonitor{
		objs:      cpuObjs,
		hwPerf:    hwPerf,
		avail:     avail,
		tp:        tp,
		collector: collector,
	}
	if hwPerf != nil {
		collector.source = monitor
		collector.avail = avail
	}
	monitor.stop = onceStop(collector, monitor.freeze)
	collector.Start()

	return monitor, nil
}

// membarrierCmdGlobal is MEMBARRIER_CMD_GLOBAL: the kernel waits out an RCU
// grace period before returning.
const membarrierCmdGlobal = 1

// freeze stops the sched_switch handler from producing records. It sets
// pmu_frozen and then waits out an RCU grace period: the handler runs
// inside an RCU read-side section, so every handler that may have read the
// flag clear has returned, and every later one reads it set. An error means
// a handler may still submit, so the result may be incomplete; on a
// nohz_full kernel membarrier refuses the command and freeze says so.
func (m *PMUMonitor) freeze() error {
	if err := m.objs.PmuFrozen.Update(uint32(0), uint32(1), ebpf.UpdateAny); err != nil {
		return fmt.Errorf("freeze PMU handler: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_MEMBARRIER, membarrierCmdGlobal, 0, 0); errno != 0 {
		return fmt.Errorf("wait for running PMU handlers: membarrier: %w", errno)
	}
	return nil
}

// Totals reads every process's counter totals, summed over CPUs, and the
// loss counts.
func (m *PMUMonitor) Totals() (map[uint32]cpuPmuAcc, metrics.PMULoss, error) {
	totals := make(map[uint32]cpuPmuAcc)
	var (
		tgid uint32
		per  []cpuPmuAcc
	)
	it := m.objs.PmuAccMap.Iterate()
	for it.Next(&tgid, &per) {
		var sum cpuPmuAcc
		for _, a := range per {
			for e := range pmuNrEvents {
				sum.Raw[e] += a.Raw[e]
				sum.Estimate[e] += a.Estimate[e]
				sum.Enabled[e] += a.Enabled[e]
				sum.Running[e] += a.Running[e]
				sum.Unmeasured[e] += a.Unmeasured[e]
			}
		}
		totals[tgid] = sum
	}
	if err := it.Err(); err != nil {
		return nil, metrics.PMULoss{}, fmt.Errorf("read pmu_acc_map: %w", err)
	}

	var stats []cpuPmuStats
	if err := m.objs.PmuStatsMap.Lookup(uint32(0), &stats); err != nil {
		return nil, metrics.PMULoss{}, fmt.Errorf("read pmu_stats_map: %w", err)
	}
	var loss metrics.PMULoss
	for _, s := range stats {
		loss.ReadErrors += s.ReadErrors
		loss.Gaps += s.Gaps
		loss.GapEnabledNs += s.GapEnabledNs
		loss.InsertFailures += s.InsertFailures
	}
	return totals, loss, nil
}

// onceStop returns a stop that ends c's collection on its first call and
// returns that call's result on every call.
func onceStop(c *CPUUsageCollector, freeze func() error) func() error {
	return sync.OnceValue(func() error { return c.Stop(freeze) })
}

// Stop ends collection: after it returns the metrics are final and every
// record the handler submitted has been read. An error means the result may
// be incomplete. Calling it again returns the same result.
func (m *PMUMonitor) Stop() error {
	return m.stop()
}

// PrintMetrics prints collected metrics
// PrintMetricsRootFirst prints a follow-mode capture, root first.
func (m *PMUMonitor) PrintMetricsRootFirst(root uint32) {
	m.collector.PrintMetricsRootFirst(root)
}

// SetFollowRoot marks root as the followed root, so exported snapshots
// carry it and console output prints it first.
func (m *PMUMonitor) SetFollowRoot(root uint32) {
	m.collector.mu.Lock()
	m.collector.root = root
	m.collector.mu.Unlock()
}

func (m *PMUMonitor) PrintMetrics(systemWide, perPID bool) {
	m.collector.PrintMetrics(systemWide, perPID)
}

// GetMetricsSnapshot returns a snapshot of the current metrics.
func (m *PMUMonitor) GetMetricsSnapshot(systemWide bool) *metrics.MetricsSnapshot {
	return m.collector.GetSnapshot(systemWide)
}

// ExportMetrics exports metrics using the provided exporters.
func (m *PMUMonitor) ExportMetrics(ctx context.Context, systemWide bool, exporters ...metrics.Exporter) error {
	return m.collector.ExportMetrics(ctx, systemWide, exporters...)
}

// Close releases all resources associated with the monitor
func (m *PMUMonitor) Close() {
	if err := m.Stop(); err != nil {
		log.Printf("PMU: %v", err)
	}
	_ = m.tp.Close()
	if m.hwPerf != nil {
		_ = m.hwPerf.Close()
	}
	_ = m.objs.Close()
}
