package offcpu

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"

	"github.com/dpsoft/perf-agent/internal/bpfstack"
	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/pprof"
	"github.com/dpsoft/perf-agent/symbolize"
	"github.com/dpsoft/perf-agent/unwind/procmap"
)

// Profiler handles off-CPU profiling with stack traces
type Profiler struct {
	capture          *pprof.CaptureWindow
	objs             *offcpuObjects
	symbolizer       symbolize.Symbolizer
	kernelSymbolizer symbolize.KernelSymbolizer
	resolver         *procmap.Resolver
	warmer           *procmap.Warmer
	link             link.Link
	tags             []string
	labels           map[string]string
	follow           *proctree.Tracker // non-nil: follow mode
}

// stackBuilder accumulates symbolized stack frames
type stackBuilder struct {
	stack []pprof.Frame
}

func (s *stackBuilder) append(f pprof.Frame) {
	s.stack = append(s.stack, f)
}

// NewProfiler creates a new off-CPU profiler.
//
// kernelStacks gates the BPF program's kernel-stack capture (set from
// cfg.KernelStacks). When false, kernel-stack capture is fully bypassed
// at sample time. The off-CPU FP profiler has no per-PID pid_config
// setter, so the gate lives entirely in the BPF program.
//
// follow, when non-nil, is follow mode: the program admits the tracker's
// followed set instead of pid_filter, samples are labelled with pid and
// comm, and the address cache follows the set (see profile.NewProfiler).
func NewProfiler(pid int, systemWide bool, tags []string, labels map[string]string, sym symbolize.Symbolizer, kernelSym symbolize.KernelSymbolizer, kernelStacks bool, follow *proctree.Tracker) (*Profiler, error) {
	spec, err := loadOffcpu()
	if err != nil {
		return nil, fmt.Errorf("load offcpu spec: %w", err)
	}

	// Set system_wide variable in eBPF program
	if err := spec.Variables["system_wide"].Set(systemWide); err != nil {
		return nil, fmt.Errorf("set system_wide variable: %w", err)
	}

	// Set kernel_stacks_enabled before LoadAndAssign so the BPF program's
	// gate evaluates correctly on first sample.
	if err := spec.Variables["kernel_stacks_enabled"].Set(kernelStacks); err != nil {
		return nil, fmt.Errorf("set kernel_stacks_enabled: %w", err)
	}

	var opts *ebpf.CollectionOptions
	if follow != nil {
		if err := spec.Variables["follow_mode"].Set(true); err != nil {
			return nil, fmt.Errorf("set follow_mode: %w", err)
		}
		opts = &ebpf.CollectionOptions{MapReplacements: map[string]*ebpf.Map{"followed": follow.Map()}}
	}

	objs := &offcpuObjects{}
	if err := spec.LoadAndAssign(objs, opts); err != nil {
		return nil, fmt.Errorf("load offcpu objects: %w", err)
	}

	// Configure PID filter only for the targeted mode
	if !systemWide && follow == nil {
		trackValue := uint8(1)
		if err := objs.PidFilter.Update(uint32(pid), &trackValue, ebpf.UpdateAny); err != nil {
			_ = objs.Close()
			return nil, fmt.Errorf("configure PID filter: %w", err)
		}
	}

	// Attach to sched_switch tracepoint
	tp, err := link.AttachTracing(link.TracingOptions{
		Program: objs.OffcpuSchedSwitch,
	})
	if err != nil {
		_ = objs.Close()
		return nil, fmt.Errorf("attach tp_btf sched_switch: %w", err)
	}

	resolver := procmap.NewResolver()
	pr := &Profiler{
		objs:             objs,
		symbolizer:       sym,
		kernelSymbolizer: kernelSym,
		resolver:         resolver,
		link:             tp,
		tags:             tags,
		labels:           labels,
		follow:           follow,
	}
	if follow != nil {
		follow.Subscribe(proctree.NewCacheFollower(resolver, proctree.NewOwners(follow.Current)))
		return pr, nil
	}

	// See the same block in profile/profiler.go: mappings are read at collect
	// time, so a process that exited during the capture resolves to nothing
	// unless it was read while alive. Issue #56. Off-CPU is if anything more
	// exposed — a process that blocked and then exited is precisely the thing
	// this profiler exists to show.
	if systemWide {
		pr.warmer = procmap.NewWarmer(resolver, 0)
		pr.warmer.Start()
	} else if pid > 0 {
		resolver.Warm(uint32(pid))
	}
	return pr, nil
}

// Close releases all resources associated with the profiler.
// The symbolizer is owned by the Agent; we do not close it here.
func (pr *Profiler) Close() {
	if pr.warmer != nil {
		pr.warmer.Stop()
	}
	pr.resolver.Close()
	_ = pr.link.Close()
	_ = pr.objs.Close()
}

// Collect writes the profile to the provided writer (supports streaming).
// The output is gzip-compressed pprof data.
func (pr *Profiler) Collect(w io.Writer) error {
	m := pr.objs.OffcpuCounts
	mapSize := m.MaxEntries()

	keys := make([]offcpuOffcpuKey, mapSize)
	values := make([]uint64, mapSize)

	opts := &ebpf.BatchOptions{}
	cursor := new(ebpf.MapBatchCursor)

	n, err := m.BatchLookupAndDelete(cursor, keys, values, opts)
	if n > 0 {
		log.Printf("Off-CPU BatchLookupAndDelete: %d samples", n)
	}

	if errors.Is(err, ebpf.ErrKeyNotExist) {
		// Expected when a map is empty or all entries processed
	} else if err != nil {
		log.Printf("Off-CPU BatchLookupAndDelete error: %v", err)
	}

	if n == 0 {
		log.Println("No off-CPU samples collected")
		return nil
	}

	builders := pprof.NewProfileBuilders(pprof.BuildersOptions{
		Capture:       pr.capture,
		SampleRate:    1, // Not used for off-CPU but needed for builder
		PerPIDProfile: false,
		Comments:      pr.tags,
		Resolver:      pr.resolver,
		Labels:        pr.labels,
	})

	// PIDs already refreshed in this collect pass; see profile/profiler.go.
	refreshed := make(map[uint32]struct{}, n)

	for i := 0; i < n; i++ {
		key := keys[i]
		value := values[i]

		// Use PID from a sample key for symbolization
		samplePid := key.Pid
		// Fresh mappings for a live process, the warmed snapshot for one that
		// is gone. Refresh rather than Invalidate so the second case keeps
		// what it has. Issue #56.
		if _, done := refreshed[samplePid]; !done {
			refreshed[samplePid] = struct{}{}
			pr.resolver.Refresh(samplePid)
		}

		// Kernel stack lookup — only when BPF gated a valid stack ID.
		var kernelIPs []uint64
		if key.KernStack >= 0 {
			if kernBytes, err := pr.objs.Stackmap.LookupBytes(uint32(key.KernStack)); err == nil {
				kernelIPs = bpfstack.ExtractIPs(kernBytes)
			}
		}

		stack, err := pr.objs.Stackmap.LookupBytes(uint32(key.UserStack))
		if err != nil {
			log.Printf("Failed to lookup user stack: %v", err)
			continue
		}

		if len(stack) == 0 {
			continue
		}

		sb := new(stackBuilder)

		// Extract all non-zero IPs first, then batch-symbolize in a
		// single call through the symbolize.Symbolizer interface. Per-call
		// overhead dominates for short stacks; one batched call is
		// dramatically cheaper than one per IP.
		ips := bpfstack.ExtractIPs(stack)
		// Same kernel-leak split as profile/profiler.go: route
		// kernel-range IPs that surfaced in the user stack walker
		// to the kernel symbolizer where they belong.
		ips, strayKernelIPs := bpfstack.SplitUserKernelIPs(ips)
		if len(strayKernelIPs) > 0 {
			kernelIPs = append(strayKernelIPs, kernelIPs...)
		}
		if len(ips) > 0 || len(kernelIPs) > 0 {
			var userFrames, kernelFrames []symbolize.Frame
			if len(ips) > 0 {
				userFrames, err = pr.symbolizer.SymbolizeProcess(samplePid, ips)
				if err != nil {
					log.Printf("Failed to symbolize user: %v", err)
				}
			}
			if len(kernelIPs) > 0 {
				kernelFrames, err = pr.kernelSymbolizer.SymbolizeKernel(kernelIPs)
				if err != nil {
					log.Printf("Failed to symbolize kernel: %v", err)
				}
			}
			// Kernel frames are leaf-side, so they go first: the pprof proto
			// specifies Sample.Location[0] is the LEAF. See #163.
			for _, f := range symbolize.ToProfFramesKernel(kernelFrames) {
				sb.append(f)
			}
			for _, f := range symbolize.ToProfFrames(userFrames) {
				sb.append(f)
			}
		}

		sample := pprof.ProfileSample{
			Pid:         samplePid,
			Aggregation: pprof.SampleAggregated,
			SampleType:  pprof.SampleTypeOffCpu,
			Stack:       sb.stack,
			Value:       value,
		}
		if pr.follow != nil {
			sample.Labels = pr.follow.SampleLabels(samplePid)
		}
		builders.AddSample(&sample)
	}

	// Write profile directly to the provided writer
	symbolize.LogSymbolizationCost(pr.symbolizer, "offcpu")

	for _, builder := range builders.Builders {
		_, err = builder.Write(w)
		if err != nil {
			return fmt.Errorf("write off-CPU profile: %w", err)
		}
		break // Only need first builder for non-per-PID profile
	}

	return nil
}

// CollectAndWrite collects samples and writes the profile to the specified path.
// This is a convenience wrapper around Collect for file-based output.
func (pr *Profiler) CollectAndWrite(outputPath string) error {
	file, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("create off-CPU profile file: %w", err)
	}
	defer func() { _ = file.Close() }()

	if err := pr.Collect(file); err != nil {
		return err
	}

	log.Printf("Off-CPU profile written to %s", outputPath)
	return nil
}

// SetCapture supplies metadata for the next collection; call before Collect.
func (pr *Profiler) SetCapture(c pprof.CaptureWindow) { pr.capture = &c }
