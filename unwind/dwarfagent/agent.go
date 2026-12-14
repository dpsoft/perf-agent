package dwarfagent

import (
	"fmt"
	"io"
	"os"

	"github.com/cilium/ebpf"

	"github.com/dpsoft/perf-agent/internal/perfdata"
	"github.com/dpsoft/perf-agent/internal/perfevent"
	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/pprof"
	"github.com/dpsoft/perf-agent/profile"
	"github.com/dpsoft/perf-agent/symbolize"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
	"github.com/dpsoft/perf-agent/unwind/interp"
)

// mmapEventSourceCloser is the local-to-dwarfagent interface that both
// *ehmaps.MmapWatcher and *ehmaps.MultiCPUMmapWatcher satisfy. Used by
// session.watcher as well.
type mmapEventSourceCloser interface {
	Events() <-chan ehmaps.MmapEventRecord
	Close() error
}

// Mode controls the CFI install policy for dwarfagent.Profiler.
type Mode int

const (
	// ModeEager compiles CFI for every binary visible at startup
	// (systemWide: AttachAllProcesses; per-PID: AttachAllMappings).
	// Selected by --unwind dwarf. Today's behavior.
	ModeEager Mode = iota

	// ModeLazy populates pid_mappings only at startup; CFI compile
	// is deferred to the first BPF→userspace miss notification.
	// Selected by --unwind auto with -a (system-wide). For --pid N
	// ModeLazy falls back to ModeEager (compile cost is already
	// negligible per bench data).
	ModeLazy
)

// Profiler is the DWARF-capable CPU profiler. Same public shape as
// profile.Profiler (Collect / CollectAndWrite / Close) so
// perfagent.Agent can swap on --unwind. Most heavy lifting lives in
// the embedded *session — Profiler only adds the per-CPU perf-event Set.
type Profiler struct {
	*session
	sampleRate int
	perfSet    *perfevent.Set
}

// NewProfilerWithMode is the variant of NewProfiler that accepts both
// an optional Hooks struct and a Mode. Pass ModeEager + nil hooks for
// the same behavior as NewProfiler.
//
// eventSpec selects the perf-event source. Pass nil to default to software
// cpu-clock at sampleRate Hz; when non-nil, sampleRate is ignored. Used by
// the agent to keep perf_event_open and perf.data attr in sync.
//
// kernelStacks is forwarded to profile.LoadPerfDwarf so the BPF program's
// kernel_stacks_enabled global is set before LoadAndAssign. When false,
// kernel-stack capture is fully bypassed at sample time. kernelSym
// symbolizes the per-sample kernel IPs; pass symbolize.NoopKernelSymbolizer{}
// when kernelStacks is false (or callers don't have a kernel symbolizer
// yet — Task 6 wires the real one through the Agent).
//
// follow, when non-nil, is follow mode (see newSession); the mode is eager.
func NewProfilerWithMode(pid int, systemWide bool, cpus []uint, tags []string, sampleRate int, hooks *Hooks, mode Mode, labels map[string]string, perfData *perfdata.Writer, eventSpec *perfevent.EventSpec, sym symbolize.Symbolizer, kernelSym symbolize.KernelSymbolizer, kernelStacks bool, follow *proctree.Tracker) (*Profiler, error) {
	if !systemWide && pid <= 0 {
		return nil, fmt.Errorf("dwarfagent: pid must be > 0 when systemWide=false")
	}
	// Per-PID always eager regardless of caller-passed mode (per spec).
	if !systemWide || follow != nil {
		mode = ModeEager
	}
	var followed *ebpf.Map
	if follow != nil {
		followed = follow.Map()
	}
	objs, err := profile.LoadPerfDwarf(systemWide, kernelStacks, followed)
	if err != nil {
		return nil, fmt.Errorf("load perf_dwarf: %w", err)
	}
	if !systemWide && follow == nil {
		if err := objs.AddPID(uint32(pid)); err != nil {
			_ = objs.Close()
			return nil, fmt.Errorf("add pid to filter: %w", err)
		}
	}

	sess, err := newSession(objs, pid, systemWide, cpus, tags, "dwarfagent", hooks, mode, labels, perfData, sym, kernelSym, follow)
	if err != nil {
		_ = objs.Close()
		return nil, err
	}

	spec := perfevent.EventSpec{
		Type:         perfevent.PerfTypeSoftware,
		Config:       perfevent.PerfCountSWCPUClock,
		SamplePeriod: uint64(sampleRate),
		Frequency:    true,
	}
	if eventSpec != nil {
		spec = *eventSpec
	}
	perfSet, err := perfevent.OpenAll(objs.Program(), cpus, spec, perfevent.WithDeferredEnable())
	if err != nil {
		_ = sess.close()
		return nil, err
	}
	p := &Profiler{session: sess, sampleRate: sampleRate, perfSet: perfSet}

	sess.runTracker()
	sess.readerWG.Add(1)
	go sess.consumeRingbuf(aggregateCPUSample)

	if mode == ModeLazy {
		sess.drainerWG.Go(sess.consumeCFIMisses)
	}

	return p, nil
}

// NewProfilerWithHooks is the ModeEager variant of NewProfilerWithMode.
// Pass nil for labels when no per-sample static labels are needed.
func NewProfilerWithHooks(pid int, systemWide bool, cpus []uint, tags []string, sampleRate int, hooks *Hooks, labels map[string]string, perfData *perfdata.Writer, eventSpec *perfevent.EventSpec, sym symbolize.Symbolizer, kernelSym symbolize.KernelSymbolizer, kernelStacks bool) (*Profiler, error) {
	return NewProfilerWithMode(pid, systemWide, cpus, tags, sampleRate, hooks, ModeEager, labels, perfData, eventSpec, sym, kernelSym, kernelStacks, nil)
}

// NewProfiler loads the perf_dwarf BPF program, wires ehmaps via
// newSession, opens per-CPU perf events at sampleRate Hz, attaches
// the BPF program to each, and starts the ringbuf reader + tracker
// goroutines.
//
// On error, every resource created is closed before returning.
// Callers should NOT call Close on a Profiler they received as (nil, err).
func NewProfiler(pid int, systemWide bool, cpus []uint, tags []string, sampleRate int, labels map[string]string, perfData *perfdata.Writer, eventSpec *perfevent.EventSpec, sym symbolize.Symbolizer, kernelSym symbolize.KernelSymbolizer, kernelStacks bool) (*Profiler, error) {
	return NewProfilerWithHooks(pid, systemWide, cpus, tags, sampleRate, nil, labels, perfData, eventSpec, sym, kernelSym, kernelStacks)
}

// aggregateCPUSample is the CPU-specific ringbuf aggregator: each
// sample counts once; blocking-ns isn't meaningful here. Wrapped as a
// free function so consumeRingbuf can pass it generically.
//
// kernelIPs is the resolved kernel stack from consumeRingbuf's kernel
// stackmap lookup (empty when --kernel-stacks is off). We stash it under
// the same sampleKey so collect() can symbolize it leaf-side with the
// user frames.
func aggregateCPUSample(s *session, sample Sample, kernelIPs []uint64) {
	// Decode the tagged slots ONCE, here, where every sample passes exactly
	// once: the counters below are per-sample, and both the perf.data export
	// and the stashed stack want the same decoding (issue #83).
	slots, truncatedPair := interp.SplitSlots(sample.PCs, sample.Tags)
	countInterpSlots(slots, truncatedPair)

	key := sampleKey{pid: sample.PID, hash: hashStack(sample.PCs, sample.Tags)}
	s.mu.Lock()
	s.samples[key]++
	s.stashStack(key, slots)
	s.stashKernelStack(key, kernelIPs)
	s.mu.Unlock()
	// perf.data's user-IP callchain is a list of INSTRUCTION POINTERS by
	// definition — every consumer of the file (perf report, pprof converters,
	// FlameScope) resolves them against the process's mappings. A Python
	// frame's two slots are a code-object address and an encoded instruction
	// word, so shipping them here would put two addresses that are not code
	// into the callchain of a format that has no way to say otherwise. This
	// slice has no representation for a Python frame, so the honest export is
	// the native subset; the Python frames are in the pprof output, which
	// does. Issue #83.
	if s.perfData != nil {
		if ips := interp.NativeIPs(slots); len(ips) > 0 {
			s.perfData.AddSample(perfdata.SampleRecord{
				IP:        ips[0],
				Pid:       sample.PID,
				Tid:       sample.TID,
				Time:      sample.TimeNs,
				Period:    1,
				UserIPs:   ips,
				KernelIPs: kernelIPs,
			})
		}
	}
}

// Collect writes a gzipped pprof to w. Output is SampleTypeCpu with
// count-weighted samples.
func (p *Profiler) Collect(w io.Writer) error {
	return p.collect(w, pprof.SampleTypeCpu, p.sampleRate)
}

// CollectAndWrite is a file-path convenience wrapper.
func (p *Profiler) CollectAndWrite(outputPath string) error {
	f, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("create profile file: %w", err)
	}
	defer func() { _ = f.Close() }()
	return p.Collect(f)
}

// Close closes the per-CPU perf-event Set, then delegates the rest to
// session.close (ringbuf reader, watcher, symbolizer, BPF handle).
// Idempotent at the stop-channel level.
func (p *Profiler) Close() error {
	_ = p.perfSet.Close()
	return p.close()
}

// AttachStats returns the (pidCount, binaryCount) recorded by newSession's
// initial AttachAllProcesses/AttachAllMappings call. For per-PID profilers,
// pidCount is always 1. For system-wide, pidCount is the number of distinct
// PIDs successfully scanned. binaryCount is the number of distinct binaries
// (by build-id) compiled into the BPF maps.
//
// Returns (0, 0) if the initial attach failed (the agent still ran in
// FP-only mode for unattached binaries).
func (p *Profiler) AttachStats() (pidCount, binaryCount int) {
	return p.attachStats.pidCount, p.attachStats.binaryCount
}

// MissStats returns a snapshot of the lazy-CFI drainer's lifetime
// counters. Returns the zero value in eager mode (drainer never spawned).
func (p *Profiler) MissStats() MissStats {
	return p.missCounters.snapshot()
}
