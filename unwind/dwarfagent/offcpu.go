package dwarfagent

import (
	"fmt"
	"io"
	"os"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/pprof"
	"github.com/dpsoft/perf-agent/profile"
	"github.com/dpsoft/perf-agent/symbolize"
	"github.com/dpsoft/perf-agent/unwind/interp"
)

// OffCPUProfiler is the DWARF-capable off-CPU profiler. Same public
// shape as offcpu.Profiler (Collect / CollectAndWrite / Close). Most
// lifecycle lives in the embedded *session; OffCPUProfiler only adds
// the single tp_btf link.
type OffCPUProfiler struct {
	*session
	link link.Link
}

// NewOffCPUProfilerWithHooks is the variant of NewOffCPUProfiler that
// accepts an optional observation surface. Pass nil hooks for the same
// behavior as NewOffCPUProfiler.
//
// kernelStacks is forwarded to profile.LoadOffCPUDwarf so the BPF
// program's kernel_stacks_enabled global is set before LoadAndAssign.
// When false, kernel-stack capture is fully bypassed at sample time.
// kernelSym symbolizes the per-sample kernel IPs; pass
// symbolize.NoopKernelSymbolizer{} when kernelStacks is false.
//
// follow, when non-nil, is follow mode (see newSession).
func NewOffCPUProfilerWithHooks(pid int, systemWide bool, cpus []uint, tags []string, hooks *Hooks, labels map[string]string, sym symbolize.Symbolizer, kernelSym symbolize.KernelSymbolizer, kernelStacks bool, follow *proctree.Tracker) (*OffCPUProfiler, error) {
	if !systemWide && pid <= 0 {
		return nil, fmt.Errorf("dwarfagent: pid must be > 0 when systemWide=false")
	}
	var followed *ebpf.Map
	if follow != nil {
		followed = follow.Map()
	}
	objs, err := profile.LoadOffCPUDwarf(systemWide, kernelStacks, followed)
	if err != nil {
		return nil, fmt.Errorf("load offcpu_dwarf: %w", err)
	}
	if !systemWide && follow == nil {
		if err := objs.AddPID(uint32(pid)); err != nil {
			_ = objs.Close()
			return nil, fmt.Errorf("add pid to filter: %w", err)
		}
	}

	sess, err := newSession(objs, pid, systemWide, cpus, tags, "dwarfagent (offcpu)", hooks, ModeEager, labels, nil, sym, kernelSym, follow)
	if err != nil {
		_ = objs.Close()
		return nil, err
	}

	tpLink, err := link.AttachTracing(link.TracingOptions{Program: objs.Program()})
	if err != nil {
		_ = sess.close()
		return nil, fmt.Errorf("attach tp_btf: %w", err)
	}

	p := &OffCPUProfiler{session: sess, link: tpLink}
	sess.runTracker()
	sess.readerWG.Add(1)
	go sess.consumeRingbuf(aggregateOffCPUSample)

	return p, nil
}

// NewOffCPUProfiler loads the offcpu_dwarf BPF program, wires ehmaps
// via newSession, attaches the tp_btf program via link.AttachTracing,
// and starts the ringbuf reader + tracker goroutines.
//
// On error, every resource created is closed before returning.
// Callers should NOT call Close on an OffCPUProfiler they received
// as (nil, err).
func NewOffCPUProfiler(pid int, systemWide bool, cpus []uint, tags []string, labels map[string]string, sym symbolize.Symbolizer, kernelSym symbolize.KernelSymbolizer, kernelStacks bool) (*OffCPUProfiler, error) {
	return NewOffCPUProfilerWithHooks(pid, systemWide, cpus, tags, nil, labels, sym, kernelSym, kernelStacks, nil)
}

// aggregateOffCPUSample is the off-CPU-specific ringbuf aggregator:
// samples that never saw a switch-IN (Value == 0) are skipped; valid
// samples add their blocking-ns into the accumulator. kernelIPs (when
// --kernel-stacks is on) is stashed alongside the user PCs so collect()
// can symbolize it leaf-side.
func aggregateOffCPUSample(s *session, sample Sample, kernelIPs []uint64) {
	if sample.Value == 0 {
		return
	}
	// See aggregateCPUSample: decode the tagged slots once, here, where every
	// sample passes exactly once, and count per sample (issue #83).
	slots, truncatedPair := interp.SplitSlots(sample.PCs, sample.Tags)
	countInterpSlots(slots, truncatedPair)

	key := sampleKey{pid: sample.PID, hash: hashStack(sample.PCs, sample.Tags)}
	s.mu.Lock()
	s.samples[key] += sample.Value
	s.stashStack(key, slots)
	s.stashKernelStack(key, kernelIPs)
	s.mu.Unlock()
}

// Collect writes a gzipped pprof to w. SampleType is off-CPU; sample
// values are accumulated blocking-ns.
func (p *OffCPUProfiler) Collect(w io.Writer) error {
	return p.collect(w, pprof.SampleTypeOffCpu, 0)
}

// CollectAndWrite is a file-path convenience wrapper.
func (p *OffCPUProfiler) CollectAndWrite(outputPath string) error {
	f, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("create profile file: %w", err)
	}
	defer func() { _ = f.Close() }()
	return p.Collect(f)
}

// Close closes the tp_btf link, then delegates the rest to
// session.close. Idempotent.
func (p *OffCPUProfiler) Close() error {
	if p.link != nil {
		_ = p.link.Close()
		p.link = nil
	}
	return p.close()
}

// AttachStats returns the (pidCount, binaryCount) recorded by newSession's
// initial AttachAllProcesses/AttachAllMappings call. See
// (*Profiler).AttachStats for full semantics.
func (p *OffCPUProfiler) AttachStats() (pidCount, binaryCount int) {
	return p.attachStats.pidCount, p.attachStats.binaryCount
}
