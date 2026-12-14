// Package perfagent provides a library interface for the performance monitoring agent.
package perfagent

import (
	"io"
	"time"

	"github.com/dpsoft/perf-agent/gpu"
	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/metrics"
)

// Config holds the configuration for the performance agent.
type Config struct {
	// CaptureID links profiles and device telemetry from this agent run.
	CaptureID string
	// GPUTelemetryReport is an optional bounded consumer, frozen before the
	// agent records its capture end. Continuous exporters have separate lifetimes.
	GPUTelemetryReport *metrics.GPUReportCollector

	// PID is the target process ID to monitor (0 for system-wide).
	PID int

	// SystemWide enables system-wide profiling of all processes.
	SystemWide bool

	// FollowChildren also profiles every descendant of PID, including
	// processes it starts during the capture.
	FollowChildren bool

	// GPUMaxWorkers, when set, caps how many followed workers this agent
	// lets activate GPU profiling (--gpu-max-workers). Workers must run the
	// shim in grant mode (PERFAGENT_GPU_ACTIVATION=grant); the rest stay
	// dormant for life. Nil: no cap. Needs FollowChildren and EnableGPU.
	GPUMaxWorkers *gpuquota.Limit
	// GPUMaxWorkersLedger caps the records the quota ledger holds (1..65536,
	// default 4096). See WithGPUMaxWorkersLedger.
	GPUMaxWorkersLedger int
	// GPUWorkerHealthTimeout is how long a granted worker may launch without
	// a valid execution before it is reported unhealthy. Default 30 s.
	GPUWorkerHealthTimeout time.Duration

	gpuMaxWorkersPercent   bool // set by WithGPUMaxWorkersPercent
	gpuMaxWorkersLedgerSet bool // set by WithGPUMaxWorkersLedger

	// EnableCPUProfile enables CPU profiling with stack traces.
	EnableCPUProfile bool

	// CPUProfilePath is the output path for CPU profiles.
	CPUProfilePath string

	// CPUProfileWriter is an optional writer for CPU profile output.
	// If set, profile data is written here instead of to CPUProfilePath.
	CPUProfileWriter io.Writer

	// EnableOffCPUProfile enables off-CPU profiling with stack traces.
	EnableOffCPUProfile bool

	// OffCPUProfilePath is the output path for off-CPU profiles.
	OffCPUProfilePath string

	// OffCPUProfileWriter is an optional writer for off-CPU profile output.
	// If set, profile data is written here instead of to OffCPUProfilePath.
	OffCPUProfileWriter io.Writer

	// PerfDataOutput is the path for a kernel-format perf.data file. Empty
	// disables emission. Set via WithPerfDataOutput. Only on-CPU samples
	// are written; off-CPU and PMU modes ignore this option.
	PerfDataOutput string

	// CPUFlamegraphPath is the path for a self-contained HTML flame graph
	// rendered from the CPU profile this run writes. Empty disables it.
	// Set via WithCPUFlamegraph.
	//
	// The renderer reads back the pprof file the agent just wrote, so it
	// only runs when the profile went to a path. With CPUProfileWriter
	// there is no file to re-read and the agent says so rather than
	// quietly skipping.
	CPUFlamegraphPath string

	// OffCPUFlamegraphPath is the same for the off-CPU profile. Set via
	// WithOffCPUFlamegraph.
	OffCPUFlamegraphPath string

	// EnableGPU enables GPU profiling alongside the CPU and off-CPU
	// collectors. The target must already have loaded the CUPTI adapter
	// through CUDA_INJECTION64_PATH: injection happens during cuInit and
	// cannot be added to a live process, so the agent attaches rather than
	// launching. See issue #154 and package gpuprofile.
	EnableGPU bool

	// GPUShimPath is the adapter the target loaded. The uprobe attaches to
	// this file's INODE, so it must be the same file the target mapped --
	// identical bytes at another path is a different target.
	GPUShimPath string

	// GPUPerExecutionSamples keeps one GPU sample per kernel execution, each
	// with its gpu_correlation label, instead of merging executions by stack
	// and labels. Memory then grows with the number of kernels.
	GPUPerExecutionSamples bool

	// GPUExecutionsPath, if set, streams the per-execution detail of the
	// aggregated GPU profile to this file. See gpu/execlog.
	GPUExecutionsPath string

	// ExternalOutputPaths are files the caller writes during the same
	// capture, outside the agent (PMU metrics, GPU telemetry). The GPU
	// executions log must not be any of them.
	ExternalOutputPaths []string

	// GPUEventRingBytes sizes the BPF event ringbuf for the GPU pipeline.
	// Zero keeps the compiled-in default. See WithGPUEventRingBytes.
	GPUEventRingBytes int
	// GPUStackMemoEntries bounds the memo of symbolized GPU launch stacks.
	// Zero keeps the default; negative disables it. See
	// WithGPUStackMemoEntries.
	GPUStackMemoEntries int

	// GPUProfilePath is the output path for the GPU profile.
	GPUProfilePath string

	// GPUProfileWriter is an optional writer for GPU profile output.
	// If set, profile data is written here instead of to GPUProfilePath.
	GPUProfileWriter io.Writer

	// GPUFlamegraphPath is the same as CPUFlamegraphPath for the GPU
	// profile. Set via WithGPUFlamegraph.
	GPUFlamegraphPath string

	// GPUPCSampling selects the GPU PC-sampling tier.
	GPUPCSampling gpu.PCSamplingTier

	// GPUKeepInstrumentationFrames leaves the profiler's own delivery path
	// in every sampled GPU stack. The elision is irreversible once the
	// profile is written, so this has to be set at capture time.
	GPUKeepInstrumentationFrames bool

	// EnablePMU enables PMU hardware counter monitoring.
	EnablePMU bool

	// PerPID shows per-PID breakdown in system-wide mode.
	PerPID bool

	// SampleRate is the CPU profiling sample rate in Hz.
	SampleRate int

	// Tags are key=value pairs to add to profiles.
	Tags []string

	// MetricsExporters are the exporters to use for metrics output.
	MetricsExporters []metrics.Exporter

	// MetricsListen, when non-empty, starts a small HTTP server on
	// the given address (e.g. ":7777" or "127.0.0.1:7777") exposing:
	//   /metrics       — Prometheus text format counters from
	//                    symbolize.Counters (kernel symbolize
	//                    batches, EPERMs, fallback engagement, etc.)
	//   /debug/pprof/  — Go runtime self-pprof handlers, so an
	//                    operator can attach `go tool pprof
	//                    http://host:port/debug/pprof/profile`
	//                    to a running perf-agent and see ITS hot
	//                    paths in real time (vs the bench-self
	//                    offline path).
	// Empty = no server, no port opened.
	MetricsListen string

	// Unwind selects the stack unwinding strategy for --profile and
	// --offcpu modes. Valid values: "fp" (frame pointer),
	// "dwarf" (DWARF CFI), "auto" (default; aliases to "dwarf",
	// and the DWARF walker already takes the FP path for FP-safe
	// frames). After options parsing, an empty string is treated
	// as "auto".
	Unwind string

	// CPUs is the list of CPUs to monitor. If nil, all online CPUs are used.
	CPUs []uint

	// Labels are static per-sample pprof labels. Merged on top of the enricher
	// output (Labels wins on key collision). Set via WithLabels.
	Labels map[string]string

	// LabelEnricher computes additional per-sample labels at agent startup
	// from the resolved host PID. Default is internal/k8slabels.FromPID.
	// Override via WithLabelEnricher; pass nil to disable defaults entirely.
	// LabelEnricherSet records whether the user explicitly called
	// WithLabelEnricher (so passing nil to disable is distinguishable from
	// not calling it at all).
	LabelEnricher    func(hostPID int) map[string]string
	LabelEnricherSet bool

	// DebuginfodURLs is the ordered list of debuginfod servers to consult for
	// off-box DWARF/executable fetching. Setting it turns network
	// symbolization on; see DebuginfodFromEnv for the environment.
	DebuginfodURLs []string

	// DebuginfodFromEnv fetches from the servers DEBUGINFOD_URLS names, when
	// DebuginfodURLs is empty.
	//
	// Off by default: the variable is usually set by the distribution, not the
	// user (Fedora ships it), and fetching during a capture costs foreground
	// latency the user never chose. See debuginfodServers. Issue #111.
	DebuginfodFromEnv bool

	// DisableDebuginfod suppresses network symbolization entirely, beating
	// both DebuginfodURLs and DebuginfodFromEnv.
	DisableDebuginfod bool

	// SymbolCacheDir overrides the debuginfod cache directory.
	// Default: /tmp/perf-agent-debuginfod.
	SymbolCacheDir string

	// SymbolCacheMaxBytes overrides the debuginfod cache size cap. Default: 2 GiB.
	SymbolCacheMaxBytes int64

	// SymbolFetchTimeout overrides per-artifact fetch timeout. Default: 5s.
	SymbolFetchTimeout time.Duration

	// SymbolFailClosed makes the agent refuse to symbolize a mapping whose
	// debuginfod fetch failed (vs. fall back to local). Default: false.
	// Note: M1 ships the option but FailClosed semantics are M2.
	SymbolFailClosed bool

	// KernelStacks enables kernel-mode stack capture and symbolization.
	// Default: false. Opt in via --kernel-stacks (CLI) or
	// WithKernelStacks() (library).
	//
	// When set:
	//   - BPF programs enable the kernel-stack capture path (a volatile
	//     bool global flipped at load time; no per-sample cost when off).
	//   - The Agent constructs a LocalKernelSymbolizer; on
	//     ErrKernelSymbolsUnavailable, falls back to NoopKernelSymbolizer
	//     + a one-time warning.
	//   - --perf-data-output emits a kernel MMAP2 record at writer init,
	//     and SampleRecord callchains carry PERF_CONTEXT_{KERNEL,USER}
	//     markers around the merged kernel+user IPs.
	KernelStacks bool
}

// Option is a functional option for configuring the Agent.
type Option func(*Config)

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		SampleRate:        99,
		CPUProfilePath:    "profile.pb.gz",
		OffCPUProfilePath: "offcpu.pb.gz",
		GPUProfilePath:    "gpu.pb.gz",
	}
}

// WithPID sets the target process ID to monitor.
func WithPID(pid int) Option {
	return func(c *Config) {
		c.PID = pid
		c.SystemWide = false
	}
}

// WithSystemWide enables system-wide profiling.
// WithGPUMaxWorkers lets at most n followed workers activate GPU profiling.
// Needs WithFollowChildren and WithGPU, and workers that run the shim with
// PERFAGENT_GPU_ACTIVATION=grant. See docs/gpu-injection.md.
func WithGPUMaxWorkers(n int) Option {
	return func(c *Config) {
		c.GPUMaxWorkers = &gpuquota.Limit{Count: n}
		c.gpuMaxWorkersPercent = false
	}
}

// WithGPUMaxWorkersPercent lets percent% of the followed workers that ask
// activate GPU profiling, rounded up and clamped to [min, max] (max 0: no
// upper bound).
func WithGPUMaxWorkersPercent(percent, minN, maxN int) Option {
	return func(c *Config) {
		c.GPUMaxWorkers = &gpuquota.Limit{Percent: percent, Min: minN, Max: maxN}
		c.gpuMaxWorkersPercent = true
	}
}

// WithGPUMaxWorkersLedger caps the quota ledger at n records (1..65536). A
// ledger that cannot hold every worker already running fails startup.
func WithGPUMaxWorkersLedger(n int) Option {
	return func(c *Config) {
		c.GPUMaxWorkersLedger = n
		c.gpuMaxWorkersLedgerSet = true
	}
}

// WithGPUWorkerHealthTimeout sets how long a granted worker may launch
// kernels without a valid execution before it is reported unhealthy.
func WithGPUWorkerHealthTimeout(d time.Duration) Option {
	return func(c *Config) { c.GPUWorkerHealthTimeout = d }
}

// WithFollowChildren also profiles every descendant of the target PID,
// including processes it starts during the capture.
func WithFollowChildren() Option {
	return func(c *Config) { c.FollowChildren = true }
}

func WithSystemWide() Option {
	return func(c *Config) {
		c.SystemWide = true
		c.PID = 0
	}
}

// WithCPUProfile enables CPU profiling and sets the output path.
func WithCPUProfile(outputPath string) Option {
	return func(c *Config) {
		c.EnableCPUProfile = true
		if outputPath != "" {
			c.CPUProfilePath = outputPath
		}
	}
}

// WithOffCPUProfile enables off-CPU profiling and sets the output path.
func WithOffCPUProfile(outputPath string) Option {
	return func(c *Config) {
		c.EnableOffCPUProfile = true
		if outputPath != "" {
			c.OffCPUProfilePath = outputPath
		}
	}
}

// WithPMU enables PMU hardware counter monitoring.
func WithPMU() Option {
	return func(c *Config) {
		c.EnablePMU = true
	}
}

// WithPerPID enables per-PID breakdown in system-wide mode.
func WithPerPID() Option {
	return func(c *Config) {
		c.PerPID = true
	}
}

// WithSampleRate sets the CPU profiling sample rate in Hz.
func WithSampleRate(hz int) Option {
	return func(c *Config) {
		c.SampleRate = hz
	}
}

// WithTags adds tags to profiles.
func WithTags(tags ...string) Option {
	return func(c *Config) {
		c.Tags = append(c.Tags, tags...)
	}
}

// WithMetricsExporter adds a metrics exporter.
func WithMetricsExporter(exp metrics.Exporter) Option {
	return func(c *Config) {
		c.MetricsExporters = append(c.MetricsExporters, exp)
	}
}

// WithMetricsListen enables the in-process HTTP server hosting
// /metrics (Prometheus text format) and /debug/pprof on the
// given address. See Config.MetricsListen.
func WithMetricsListen(addr string) Option {
	return func(c *Config) {
		c.MetricsListen = addr
	}
}

// WithCPUs sets the list of CPUs to monitor.
func WithCPUs(cpus []uint) Option {
	return func(c *Config) {
		c.CPUs = cpus
	}
}

// WithUnwind selects the stack-unwinding strategy. See Config.Unwind.
func WithUnwind(mode string) Option {
	return func(c *Config) {
		c.Unwind = mode
	}
}

// WithLabels attaches static per-sample labels to every emitted pprof
// sample. Merged with WithLabelEnricher output; static labels win on key
// collision.
func WithLabels(labels map[string]string) Option {
	return func(c *Config) {
		if c.Labels == nil {
			c.Labels = make(map[string]string, len(labels))
		}
		for k, v := range labels {
			c.Labels[k] = v
		}
	}
}

// WithLabelEnricher overrides the default label enricher (which derives
// k8s identity labels from /proc/<hostPID>/cgroup and downward-API env
// vars). Pass nil to disable all enricher-sourced labels — only labels
// from WithLabels will be attached.
func WithLabelEnricher(fn func(hostPID int) map[string]string) Option {
	return func(c *Config) {
		c.LabelEnricher = fn
		c.LabelEnricherSet = true
	}
}

// WithCPUProfileWriter enables CPU profiling and sets a writer for output.
// The writer receives gzip-compressed pprof data.
// This takes precedence over CPUProfilePath if both are set.
func WithCPUProfileWriter(w io.Writer) Option {
	return func(c *Config) {
		c.EnableCPUProfile = true
		c.CPUProfileWriter = w
	}
}

// WithOffCPUProfileWriter enables off-CPU profiling and sets a writer for output.
// The writer receives gzip-compressed pprof data.
// This takes precedence over OffCPUProfilePath if both are set.
func WithOffCPUProfileWriter(w io.Writer) Option {
	return func(c *Config) {
		c.EnableOffCPUProfile = true
		c.OffCPUProfileWriter = w
	}
}

// WithPerfDataOutput enables writing a Linux perf.data file alongside the
// pprof output. Only on-CPU samples are emitted (off-CPU and PMU modes
// ignore this). The output is consumable by perf script, perf report,
// create_llvm_prof (AutoFDO PGO), FlameGraph, hotspot, etc.
func WithPerfDataOutput(path string) Option {
	return func(c *Config) { c.PerfDataOutput = path }
}

// WithCPUFlamegraph writes a self-contained interactive HTML flame graph of
// the CPU profile, alongside the .pb.gz. One file, no external scripts or
// fonts, correct when opened straight off disk.
//
// Requires CPU profiling to be writing to a path: the flame graph is
// rendered from the profile file after it is written, not from a second
// in-memory path, so what you look at is the artifact you were given.
func WithCPUFlamegraph(path string) Option {
	return func(c *Config) { c.CPUFlamegraphPath = path }
}

// WithOffCPUFlamegraph is WithCPUFlamegraph for the off-CPU profile.
// WithGPU enables the GPU collector against the adapter the target already
// loaded through CUDA_INJECTION64_PATH.
//
// shimPath must be the SAME FILE the target mapped. The uprobe attaches by
// inode, so a rebuilt or copied adapter with identical bytes is a different
// target and the attach will find nothing.
func WithGPU(shimPath string) Option {
	return func(c *Config) {
		c.EnableGPU = true
		c.GPUShimPath = shimPath
	}
}

// WithGPUPerExecutionSamples keeps one GPU pprof sample per kernel execution
// with its gpu_correlation label, so a profile can be filtered to one kernel
// execution. Memory grows with the number of kernels.
func WithGPUPerExecutionSamples() Option {
	return func(c *Config) { c.GPUPerExecutionSamples = true }
}

// WithGPUExecutionsOutput streams the per-execution detail of the aggregated
// GPU profile (aggregated sample, correlation, value) to path. Written
// incrementally; it costs no memory per execution.
func WithGPUExecutionsOutput(path string) Option {
	return func(c *Config) { c.GPUExecutionsPath = path }
}

// WithExternalOutputs declares files the caller writes during the capture
// itself, so the agent's own outputs never replace them.
func WithExternalOutputs(paths ...string) Option {
	return func(c *Config) { c.ExternalOutputPaths = append(c.ExternalOutputPaths, paths...) }
}

// WithGPUEventRingBytes sizes the BPF event ringbuf for the GPU pipeline.
//
// The default is sized for a capture at the shim's default sampling period.
// Lowering PERFAGENT_GPU_SAMPLE_PERIOD in the target multiplies the event
// rate, and the records that overflow are the kernel activity records that
// carry GPU time -- so an undersized buffer shrinks the profile rather than
// just coarsening it. Zero keeps the default.
func WithGPUEventRingBytes(n int) Option {
	return func(c *Config) {
		c.GPUEventRingBytes = n
	}
}

// WithGPUStackMemoEntries bounds the memo of symbolized GPU launch stacks:
// a sampled launch whose call path was symbolized in the last two seconds
// reuses that result instead of calling the symbolizer again. Zero keeps the
// default (4096); a negative value disables the memo.
func WithGPUStackMemoEntries(n int) Option {
	return func(c *Config) {
		c.GPUStackMemoEntries = n
	}
}

// WithGPUProfilePath sets where the GPU profile is written.
func WithGPUProfilePath(path string) Option {
	return func(c *Config) { c.GPUProfilePath = path }
}

// WithGPUProfileWriter sends the GPU profile to w instead of a path.
func WithGPUProfileWriter(w io.Writer) Option {
	return func(c *Config) { c.GPUProfileWriter = w }
}

// WithGPUFlamegraph renders an HTML flame graph from the GPU profile.
func WithGPUFlamegraph(path string) Option {
	return func(c *Config) { c.GPUFlamegraphPath = path }
}

// WithGPUPCSampling selects the GPU PC-sampling tier.
func WithGPUPCSampling(t gpu.PCSamplingTier) Option {
	return func(c *Config) { c.GPUPCSampling = t }
}

// WithGPUKeepInstrumentationFrames keeps the profiler's own delivery path in
// every sampled GPU stack. Set at capture time or not at all: the elision
// happens before the profile is written.
func WithGPUKeepInstrumentationFrames() Option {
	return func(c *Config) { c.GPUKeepInstrumentationFrames = true }
}

func WithOffCPUFlamegraph(path string) Option {
	return func(c *Config) { c.OffCPUFlamegraphPath = path }
}

// WithDebuginfodURL appends a debuginfod server URL. Repeatable.
func WithDebuginfodURL(url string) Option {
	return func(c *Config) {
		c.DebuginfodURLs = append(c.DebuginfodURLs, url)
	}
}

// WithDebuginfodFromEnv fetches debug info from the servers named by the
// DEBUGINFOD_URLS environment variable, which is otherwise ignored.
// WithDebuginfodURL, if also given, takes precedence. Issue #111.
func WithDebuginfodFromEnv() Option {
	return func(c *Config) { c.DebuginfodFromEnv = true }
}

// WithoutDebuginfod symbolizes from local files only, ignoring
// WithDebuginfodURL and WithDebuginfodFromEnv.
func WithoutDebuginfod() Option {
	return func(c *Config) { c.DisableDebuginfod = true }
}

// WithSymbolCacheDir overrides the debuginfod cache directory.
func WithSymbolCacheDir(dir string) Option {
	return func(c *Config) { c.SymbolCacheDir = dir }
}

// WithSymbolCacheMaxBytes overrides the debuginfod cache cap.
func WithSymbolCacheMaxBytes(n int64) Option {
	return func(c *Config) { c.SymbolCacheMaxBytes = n }
}

// WithSymbolFetchTimeout overrides per-artifact fetch timeout.
func WithSymbolFetchTimeout(d time.Duration) Option {
	return func(c *Config) { c.SymbolFetchTimeout = d }
}

// WithSymbolFailClosed enables fail-closed behavior on debuginfod errors.
func WithSymbolFailClosed() Option {
	return func(c *Config) { c.SymbolFailClosed = true }
}

// WithKernelStacks enables kernel-mode stack capture + symbolization.
// Default: off.
func WithKernelStacks() Option {
	return func(c *Config) { c.KernelStacks = true }
}

// WithCaptureID supplies a shared identity for this run's profile artifacts.
func WithCaptureID(id string) Option { return func(c *Config) { c.CaptureID = id } }

// WithGPUTelemetryReport includes device aggregates in requested flamegraphs.
// Only this consumer is frozen at Stop; other exporters can continue running.
func WithGPUTelemetryReport(report *metrics.GPUReportCollector) Option {
	return func(c *Config) { c.GPUTelemetryReport = report }
}
