package perfagent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cilium/ebpf/rlimit"
	"github.com/iovisor/gobpf/pkg/cpuonline"
	"kernel.org/pub/linux/libs/security/libcap/cap"

	"github.com/dpsoft/perf-agent/cpu"
	"github.com/dpsoft/perf-agent/gpu/execlog"
	"github.com/dpsoft/perf-agent/gpuprobe"
	"github.com/dpsoft/perf-agent/gpuprofile"
	"github.com/dpsoft/perf-agent/internal/flamegraph"
	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/k8slabels"
	"github.com/dpsoft/perf-agent/internal/nspid"
	"github.com/dpsoft/perf-agent/internal/perfdata"
	"github.com/dpsoft/perf-agent/internal/perfevent"
	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/metrics"
	"github.com/dpsoft/perf-agent/offcpu"
	"github.com/dpsoft/perf-agent/pprof"
	"github.com/dpsoft/perf-agent/profile"
	"github.com/dpsoft/perf-agent/symbolize"
	"github.com/dpsoft/perf-agent/symbolize/debuginfod"
	"github.com/dpsoft/perf-agent/unwind/dwarfagent"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
	"github.com/dpsoft/perf-agent/unwind/procmap"
)

// cpuProfiler is the narrow shape both profile.Profiler and
// dwarfagent.Profiler satisfy, letting Agent dispatch on --unwind.
type cpuProfiler interface {
	SetCapture(pprof.CaptureWindow)
	Collect(w io.Writer) error
	CollectAndWrite(path string) error
	Close()
}

// dwarfProfilerAdapter wraps dwarfagent.Profiler so its Close() matches
// the void Close() the FP profiler exposes (see cpuProfiler interface).
type dwarfProfilerAdapter struct{ *dwarfagent.Profiler }

func (a dwarfProfilerAdapter) Close() {
	if err := a.Profiler.Close(); err != nil {
		log.Printf("dwarfagent.Close: %v", err)
	}
}

// offcpuProfiler is the narrow shape both offcpu.Profiler and
// dwarfagent.OffCPUProfiler satisfy, letting Agent dispatch on --unwind
// for the off-CPU path.
type offcpuProfiler interface {
	SetCapture(pprof.CaptureWindow)
	Collect(w io.Writer) error
	CollectAndWrite(path string) error
	Close()
}

// dwarfOffCPUProfilerAdapter wraps dwarfagent.OffCPUProfiler so its
// Close() matches the void Close() the FP offcpu profiler exposes.
type dwarfOffCPUProfilerAdapter struct{ *dwarfagent.OffCPUProfiler }

func (a dwarfOffCPUProfilerAdapter) Close() {
	if err := a.OffCPUProfiler.Close(); err != nil {
		log.Printf("dwarfagent.OffCPUProfiler.Close: %v", err)
	}
}

// Agent is the main performance monitoring agent.
type Agent struct {
	config    *Config
	capture   pprof.CaptureWindow
	gpuReport *metrics.GPUReport

	cpuProfiler    cpuProfiler
	offcpuProfiler offcpuProfiler
	gpuProfiler    *gpuprofile.Profiler
	pmuMonitor     *cpu.PMUMonitor
	perfDataWriter *perfdata.Writer // nil when --perf-data-output not set

	// symbolizer is the agent-owned shared symbol resolver. Selected at
	// Start() time based on whether DebuginfodURLs is non-empty.
	symbolizer symbolize.Symbolizer

	// kernelSymbolizer resolves kernel-space addresses. Initialized in
	// Start() when cfg.KernelStacks is true; otherwise NoopKernelSymbolizer.
	kernelSymbolizer symbolize.KernelSymbolizer

	// metricsSrv is the optional HTTP server hosting /metrics and
	// /debug/pprof. nil when WithMetricsListen wasn't used.
	metricsSrv *metricsServer

	// Follow mode (--follow-children). followSrc is the data source handed
	// to every profiler; followCtl is its lifecycle control. They are kept
	// apart so tests can drive the control without a tracker.
	followSrc          *proctree.Tracker
	followCtl          followControl
	followFreezeErrors uint64
	followRoot         uint32 // the followed root's host PID

	// gpuStop is the GPU profiler's Stop, set when GPU profiling runs.
	gpuStop func()
	// gpuQuotaReport is the GPU profiler's final --gpu-max-workers report,
	// read after it closed; set when GPU profiling runs.
	gpuQuotaReport func() *gpuquota.Report

	mu      sync.Mutex
	started bool
}

// pmuPrinter is the console output of the PMU monitor.
type pmuPrinter interface {
	PrintMetrics(systemWide, perPID bool)
	PrintMetricsRootFirst(root uint32)
}

// printPMU prints PMU metrics to the console. In follow mode the root comes
// first and its descendants after it in PID order; otherwise the output is
// the targeted or system-wide one.
func (a *Agent) printPMU(p pmuPrinter) {
	if a.config.FollowChildren && a.followRoot != 0 {
		p.PrintMetricsRootFirst(a.followRoot)
		return
	}
	p.PrintMetrics(a.config.SystemWide, a.config.PerPID)
}

// unwindTableStatser is a profiler that keeps per-process unwind tables.
type unwindTableStatser interface {
	UnwindTableStats() ehmaps.TrackerStats
}

var (
	_ unwindTableStatser = dwarfProfilerAdapter{}
	_ unwindTableStatser = dwarfOffCPUProfilerAdapter{}
	_ unwindTableStatser = (*gpuprofile.Profiler)(nil)
)

// followControl is the follow tracker's lifecycle, as the agent drives it.
type followControl interface {
	Run()
	Freeze() error
	Close() error
	Report() proctree.Report
}

type followHandle struct {
	src *proctree.Tracker
	ctl followControl
}

// Seams for tests.
var (
	startFollow = func(cfg proctree.Config) (followHandle, error) {
		t, err := proctree.Start(cfg)
		if err != nil {
			return followHandle{}, err
		}
		return followHandle{src: t, ctl: t}, nil
	}
	inInitPIDNamespace = proctree.InInitPIDNamespace
)

// startFollowing starts the follow tracker for hostPID. It needs the host
// PID namespace: the kernel set is keyed by host TGIDs.
func (a *Agent) startFollowing(hostPID int) error {
	inHost, err := inInitPIDNamespace()
	if err != nil {
		return fmt.Errorf("--follow-children: check the PID namespace: %w", err)
	}
	if !inHost {
		return errors.New("--follow-children needs the host PID namespace (hostPID)")
	}
	h, err := startFollow(proctree.Config{RootTGID: uint32(hostPID), Logf: log.Printf}) //nolint:gosec // a resolved host PID
	if err != nil {
		return fmt.Errorf("resolve target pid: %w", err)
	}
	a.followSrc, a.followCtl = h.src, h.ctl
	a.followRoot = uint32(hostPID) //nolint:gosec // a resolved host PID
	if a.followCtl != nil {
		r := a.followCtl.Report()
		log.Printf("follow: bootstrap done (%d processes, %d passes)", r.FollowedTotal, r.BootstrapPasses)
	}
	return nil
}

// freezeFollow is the follow barrier at the start of Stop and of cleanup.
// Tracker.Freeze silences callbacks before anything that can fail, so an
// error here is diagnostic only: counted, logged, and shutdown continues.
func (a *Agent) freezeFollow() {
	if a.followCtl == nil {
		return
	}
	if err := a.followCtl.Freeze(); err != nil {
		a.followFreezeErrors++
		log.Printf("follow: freeze: %v (callbacks are silenced; continuing)", err)
	}
}

// stopGPU stops GPU ingestion, through the recorded hook when there is one.
func (a *Agent) stopGPU() {
	if a.gpuStop != nil {
		a.gpuStop()
		return
	}
	if a.gpuProfiler != nil {
		a.gpuProfiler.Stop()
	}
}

// logFollowReport prints the follow report, with the GPU's not-followed
// count when GPU profiling ran.
//
// It runs after the profilers have closed, which joins their CFI and
// interpreter workers, so failures those workers count late are in it.
// gpuNotFollowed is read while the GPU maps are still open; profs are the
// profilers as they were before cleanup cleared them.
func (a *Agent) logFollowReport(gpuNotFollowed uint64, gpuWorkers []string, profs []any) {
	if a.followCtl == nil {
		return
	}
	r := a.followCtl.Report()
	r.GPUNotFollowed = gpuNotFollowed
	r.GPUWorkers = gpuWorkers
	for _, p := range profs {
		if u, ok := p.(unwindTableStatser); ok {
			st := u.UnwindTableStats()
			r.PoisonedCommits += st.PoisonedCommits
			r.LeakedLeases += st.LeakedLeases
		}
	}
	for _, line := range r.Lines() {
		log.Printf("follow: %s", line)
	}
	if a.followFreezeErrors > 0 {
		log.Printf("follow: freeze errors: %d", a.followFreezeErrors)
	}
}

// New creates a new Agent with the given options.
func New(opts ...Option) (*Agent, error) {
	config := DefaultConfig()
	for _, opt := range opts {
		opt(config)
	}

	// Validate configuration
	if err := config.validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	a := &Agent{config: config}

	return a, nil
}

// validateGPUMaxWorkers checks the --gpu-max-workers options.
func (c *Config) validateGPUMaxWorkers() error {
	if c.GPUMaxWorkers == nil {
		if c.gpuMaxWorkersLedgerSet {
			return errors.New("--gpu-max-workers-ledger needs --gpu-max-workers")
		}
		return nil
	}
	if !c.FollowChildren || !c.EnableGPU {
		return errors.New("--gpu-max-workers needs --follow-children and --gpu")
	}
	l := *c.GPUMaxWorkers
	if c.gpuMaxWorkersPercent {
		switch {
		case l.Percent < 1 || l.Percent > 100:
			return errors.New("--gpu-max-workers percentage must be between 1 and 100")
		case l.Min < 0 || l.Max < 0:
			return errors.New("--gpu-max-workers-min and --gpu-max-workers-max must not be negative")
		case l.Max > 0 && l.Min > l.Max:
			return errors.New("--gpu-max-workers-min is greater than --gpu-max-workers-max")
		}
	} else {
		switch {
		case l.Count < 1:
			return errors.New("--gpu-max-workers must be at least 1")
		case l.Min != 0 || l.Max != 0:
			return errors.New("--gpu-max-workers-min and --gpu-max-workers-max need a percentage")
		}
	}
	if c.gpuMaxWorkersLedgerSet && (c.GPUMaxWorkersLedger < 1 || c.GPUMaxWorkersLedger > 65536) {
		return errors.New("--gpu-max-workers-ledger must be between 1 and 65536")
	}
	return nil
}

// gpuQuota is the GPU consumer's quota configuration, nil without
// --gpu-max-workers.
func (c *Config) gpuQuota() *gpuprobe.QuotaConfig {
	if c.GPUMaxWorkers == nil {
		return nil
	}
	return &gpuprobe.QuotaConfig{
		Limit:         *c.GPUMaxWorkers,
		Ledger:        c.GPUMaxWorkersLedger,
		HealthTimeout: c.GPUWorkerHealthTimeout,
	}
}

// validate checks the configuration for errors.
// validateGPUExecutions checks the executions-log options: the log describes
// the aggregated GPU profile, needs GPU profiling, and must not be any other
// output of the capture, through a symlink either.
func (c *Config) validateGPUExecutions() error {
	if c.GPUExecutionsPath == "" {
		return nil
	}
	if !c.EnableGPU {
		return errors.New("a GPU executions log requires GPU profiling")
	}
	if c.GPUPerExecutionSamples {
		return errors.New("a GPU executions log describes the aggregated GPU profile; it cannot be combined with per-execution GPU samples")
	}
	for _, out := range c.outputPaths() {
		if execlog.SameDestination(c.GPUExecutionsPath, out) {
			return fmt.Errorf("the GPU executions log %s is also an output of this capture (%s)", c.GPUExecutionsPath, out)
		}
	}
	return nil
}

// outputPaths are the files this capture writes, its caller's included,
// other than the GPU executions log. Paths are concrete here: the CLI
// resolves "auto" names before building the options.
func (c *Config) outputPaths() []string {
	var paths []string
	add := func(enabled bool, p string) {
		if enabled && p != "" {
			paths = append(paths, p)
		}
	}
	add(c.EnableCPUProfile, c.CPUProfilePath)
	add(c.EnableOffCPUProfile, c.OffCPUProfilePath)
	add(c.EnableGPU, c.GPUProfilePath)
	add(true, c.PerfDataOutput)
	add(true, c.CPUFlamegraphPath)
	add(true, c.OffCPUFlamegraphPath)
	add(true, c.GPUFlamegraphPath)
	for _, p := range c.ExternalOutputPaths {
		add(true, p)
	}
	return paths
}

func (c *Config) validate() error {
	if len(c.CaptureID) > 256 || strings.ContainsAny(c.CaptureID, "\r\n") {
		return errors.New("capture ID must be at most 256 characters without line breaks")
	}

	if err := c.validateGPUExecutions(); err != nil {
		return err
	}

	if !c.EnableCPUProfile && !c.EnableOffCPUProfile && !c.EnableGPU && !c.EnablePMU {
		return errors.New("at least one of CPU profile, off-CPU profile, GPU profile, or PMU must be enabled")
	}

	if c.EnableGPU {
		if c.GPUShimPath == "" {
			return errors.New("GPU profiling needs the adapter path the target loaded through CUDA_INJECTION64_PATH")
		}
		if c.SystemWide {
			// PID 0 IS what the node collector uses, and it is the right
			// shape there -- but it needs hostPID and the shim-inode
			// machinery that gpu-cuda-profile's collector mode carries.
			// Accepting it here would attach, find nothing, and report
			// success. See issue #124.
			return errors.New("GPU profiling is per-process; use gpu-cuda-profile -mode collector for a node-wide attach")
		}
	}

	if c.PID != 0 && c.SystemWide {
		return errors.New("PID and system-wide are mutually exclusive")
	}

	if c.FollowChildren && c.SystemWide {
		return errors.New("--follow-children follows one process and its descendants; it cannot be combined with system-wide")
	}
	if err := c.validateGPUMaxWorkers(); err != nil {
		return err
	}

	if c.PID == 0 && !c.SystemWide {
		return errors.New("either PID or system-wide is required")
	}

	if c.PerPID && !c.SystemWide {
		return errors.New("per-PID requires system-wide mode")
	}

	if c.PerPID && !c.EnablePMU {
		return errors.New("per-PID is only valid with PMU enabled")
	}

	return nil
}

// resolveTarget translates the configured PID to its host-namespace
// counterpart and computes the final per-sample label set by running the
// configured enricher (default: internal/k8slabels.FromPID) and merging
// the static labels from WithLabels on top.
//
// If config.PID is 0 (system-wide -a mode), no translation runs and
// labels come solely from WithLabels and from any user-supplied enricher
// invoked with hostPID=0.
func (a *Agent) resolveTarget() (hostPID int, labels map[string]string, err error) {
	hostPID = a.config.PID
	if hostPID > 0 {
		hostPID, err = nspid.Translate(a.config.PID)
		if err != nil {
			return 0, nil, fmt.Errorf("resolve target pid: %w", err)
		}
	}

	labels = make(map[string]string, 8)

	// Default enricher unless the caller explicitly disabled or replaced.
	enricher := a.config.LabelEnricher
	if !a.config.LabelEnricherSet {
		enricher = func(pid int) map[string]string {
			if pid <= 0 {
				return nil
			}
			out, err := k8slabels.FromPID("/proc", pid)
			if err != nil {
				log.Printf("k8slabels.FromPID(%d): %v (continuing without k8s labels)", pid, err)
				return nil
			}
			return out
		}
	}
	if enricher != nil {
		maps.Copy(labels, enricher(hostPID))
	}
	maps.Copy(labels, a.config.Labels) // WithLabels wins on key collision
	return hostPID, labels, nil
}

// pidLogStr returns "N" when hostPID equals the user-visible PID,
// otherwise "N (host: M)" so sidecar deployments see both.
func (a *Agent) pidLogStr(hostPID int) string {
	if hostPID == a.config.PID {
		return fmt.Sprintf("%d", hostPID)
	}
	return fmt.Sprintf("%d (host: %d)", a.config.PID, hostPID)
}

// debuginfodURLsFromEnv extracts the server URLs from a DEBUGINFOD_URLS value.
//
// The variable is whitespace-separated, but it is NOT only URLs. elfutils'
// debuginfod-client also accepts policy tokens in the same list, and Fedora
// ships exactly that by default:
//
//	DEBUGINFOD_URLS="ima:enforcing https://debuginfod.fedoraproject.org/ ima:ignore"
//
// Taking every field as a server, which is what this did, hands two
// non-servers to the fetcher and asks it to resolve build-ids against them.
// Only http and https are servers here; anything else is a token this agent
// does not implement and must ignore rather than dial. Issue #109.
func debuginfodURLsFromEnv(env string) []string {
	var urls []string
	for f := range strings.FieldsSeq(env) {
		u, err := url.Parse(f)
		if err != nil {
			continue
		}
		// Scheme AND host: "https://" alone parses cleanly and is not a
		// server, and a bare path picks up no scheme at all.
		if (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			urls = append(urls, f)
		}
	}
	return urls
}

// debuginfodServers decides which debuginfod servers a capture fetches from,
// given the value of DEBUGINFOD_URLS. ignored is what the environment named
// but the capture will not use, so the caller can say so.
//
// Network symbolization is opt-in (issue #111). DEBUGINFOD_URLS alone does not
// turn it on, because the variable is usually set by the distribution rather
// than the user -- Fedora ships it -- and a capture that fetches pays for it in
// the foreground: measured against debuginfod.fedoraproject.org, 6-15s
// system-wide captures spent 13-33s symbolizing, most of it on debuginfo too
// large to arrive within the fetch timeout (167MB for Mesa's libgallium),
// which is therefore cut off and refetched on every capture. Other profiling
// agents do not fetch at capture time at all: Parca's and OpenTelemetry's
// leave symbolization to their server, and perf reads debuginfod at report
// time, not while recording.
//
// So: --no-debuginfod beats everything, explicit URLs come next, and the
// environment is consulted only when the caller asked for it.
func debuginfodServers(cfg *Config, env string) (use, ignored []string) {
	switch {
	case cfg.DisableDebuginfod:
		return nil, nil
	case len(cfg.DebuginfodURLs) > 0:
		return cfg.DebuginfodURLs, nil
	case cfg.DebuginfodFromEnv:
		return debuginfodURLsFromEnv(env), nil
	default:
		return nil, debuginfodURLsFromEnv(env)
	}
}

// symbolCache returns the debuginfod cache directory and size cap, defaults
// applied. Shared by captures and PrefetchDebuginfo, which must fill the
// cache the captures read.
func symbolCache(cfg *Config) (string, int64) {
	return cmp.Or(cfg.SymbolCacheDir, "/tmp/perf-agent-debuginfod"),
		cmp.Or(cfg.SymbolCacheMaxBytes, int64(2<<30))
}

// PrefetchDebuginfo downloads into the symbol cache the debuginfo that
// symbolizing the configured target (WithPID, or WithSystemWide for every
// process) would fetch, with no capture waiting on it.
//
// For files too large to arrive within a capture's fetch budget, which a
// capture otherwise skips (issue #224). It fetches from the same servers a
// capture would -- WithDebuginfodURL, or DEBUGINFOD_URLS with
// WithDebuginfodFromEnv -- and refuses when that is none. Profiling options
// are ignored.
func PrefetchDebuginfo(ctx context.Context, opts ...Option) (debuginfod.PrefetchResult, error) {
	cfg := DefaultConfig()
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.PID != 0 && cfg.SystemWide {
		return debuginfod.PrefetchResult{}, errors.New("PID and system-wide are mutually exclusive")
	}
	if cfg.PID == 0 && !cfg.SystemWide {
		return debuginfod.PrefetchResult{}, errors.New("a PID or system-wide is required")
	}
	urls, ignored := debuginfodServers(cfg, os.Getenv("DEBUGINFOD_URLS"))
	if len(urls) == 0 {
		msg := "no debuginfod server to prefetch from: pass --debuginfod-url, or --debuginfod to use DEBUGINFOD_URLS"
		if cfg.DisableDebuginfod {
			msg = "prefetch with --no-debuginfod has nothing to do"
		} else if len(ignored) > 0 {
			msg = fmt.Sprintf("DEBUGINFOD_URLS names %s; pass --debuginfod to prefetch from it", strings.Join(ignored, " "))
		}
		return debuginfod.PrefetchResult{}, errors.New(msg)
	}
	var pids []uint32
	if !cfg.SystemWide {
		pids = []uint32{uint32(cfg.PID)}
	}
	dir, cacheMax := symbolCache(cfg)
	return debuginfod.Prefetch(ctx, debuginfod.PrefetchOptions{
		URLs:          urls,
		CacheDir:      dir,
		CacheMaxBytes: cacheMax,
		PIDs:          pids,
		// Not SymbolFetchTimeout: that is the capture's budget, the very
		// limit prefetch exists to get out from under. Its own default.
		Logf: log.Printf,
	})
}

func chooseSymbolizer(cfg *Config, res *procmap.Resolver, logger *slog.Logger) (symbolize.Symbolizer, error) {
	urls, ignored := debuginfodServers(cfg, os.Getenv("DEBUGINFOD_URLS"))
	switch {
	case len(ignored) > 0:
		log.Printf("perf-agent: DEBUGINFOD_URLS names %s, not used: symbolizing from "+
			"local files. Pass --debuginfod to fetch debug info from it, which can "+
			"take far longer than the capture itself", strings.Join(ignored, " "))
	case len(urls) == 0 && cfg.DebuginfodFromEnv && !cfg.DisableDebuginfod:
		log.Printf("perf-agent: --debuginfod was given but DEBUGINFOD_URLS names no " +
			"http(s) server; symbolizing from local files")
	}
	if len(urls) == 0 {
		// res names the module behind an address blazesym could not resolve
		// to a symbol, so an unresolved frame reads "libcuda.so.1+0x1b71c6"
		// instead of an ASLR'd address. It is the same Resolver the
		// debuginfod branch below takes, so exactly one maps cache exists
		// per agent either way.
		//
		// It is never invalidated, which it shares with the Resolvers
		// profile/ and offcpu/ hand to the pprof builders: a PID that exits
		// and is reused within one run would keep the first process's
		// mappings. Adding module attribution here does not widen that
		// window - the builders already attribute every user frame through
		// the same kind of cache - but it does not narrow it either.
		return symbolize.NewLocalSymbolizer(symbolize.WithModuleIndex(res))
	}
	// Announced, because it is the single biggest thing that can change how
	// long a capture takes and it was previously silent. Measured on a
	// workstation: the same 5s system-wide capture took 6.4s with the local
	// symbolizer and 87s with debuginfod reachable, with nothing in the
	// output to say why (issue #109).
	log.Printf("perf-agent: debuginfod symbolization ENABLED (%d server(s): %s). "+
		"Debug info is fetched over the network on first contact with each "+
		"unknown build-id, which can take far longer than the capture itself",
		len(urls), strings.Join(urls, " "))
	cacheDir, cacheMax := symbolCache(cfg)
	// Left to the package default (5s) unless configured; see its rationale
	// in debuginfod.Options.validate. Raising it trades capture latency for
	// source detail on slow servers.
	timeout := cfg.SymbolFetchTimeout
	return debuginfod.New(debuginfod.Options{
		URLs:          urls,
		CacheDir:      cacheDir,
		CacheMaxBytes: cacheMax,
		FetchTimeout:  timeout,
		FailClosed:    cfg.SymbolFailClosed,
		Resolver:      res,
		Logger:        logger,
		Demangle:      true,
		InlinedFns:    true,
		CodeInfo:      true,
	})
}

// chooseKernelSymbolizer returns LocalKernelSymbolizer when cfg.KernelStacks
// is true and /proc/kallsyms is readable; otherwise NoopKernelSymbolizer (and
// a one-time warning if the user opted in but kallsyms is locked down). When
// cfg.KernelStacks is false, returns NoopKernelSymbolizer silently — the user
// did not opt in.
func chooseKernelSymbolizer(cfg *Config, logger *slog.Logger) symbolize.KernelSymbolizer {
	if !cfg.KernelStacks {
		return symbolize.NoopKernelSymbolizer{}
	}
	s, err := symbolize.NewLocalKernelSymbolizer()
	if err != nil {
		if logger != nil {
			logger.Warn("kernel symbols unavailable; kernel frames will be raw addresses",
				"error", err,
				"hint", "sysctl kernel.kptr_restrict=0 (and ensure perf_event_paranoid <= 2)")
		}
		return symbolize.NoopKernelSymbolizer{}
	}
	return s
}

// Start initializes and starts all enabled profilers.
func (a *Agent) Start(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.started {
		return errors.New("agent already started")
	}

	// The capture envelope includes attachment/setup, not just enabled perf events.
	a.capture = pprof.CaptureWindow{ID: cmp.Or(a.config.CaptureID, rand.Text()), StartedAt: time.Now()}
	if a.config.GPUTelemetryReport != nil {
		if err := a.config.GPUTelemetryReport.Begin(a.capture.ID, a.capture.StartedAt); err != nil {
			return err
		}
	}

	// Capabilities raised to Effective. The set is deliberately the historical
	// superset so that pre-5.8 kernels keep working:
	//
	//   CAP_BPF                - load eBPF programs and create maps
	//   CAP_PERFMON            - perf_event_open, stack traces, tracing attachment
	//   CAP_SYS_PTRACE         - read /proc/<pid>/maps and /proc/<pid>/mem of other processes
	//   CAP_CHECKPOINT_RESTORE - follow /proc/<pid>/map_files/ symlinks (blazesym symbolization)
	//   CAP_SYS_ADMIN          - only needed on kernels older than 5.8/5.9; see below
	//
	// CAP_SYS_ADMIN is retained for backward compatibility, not because current
	// kernels need it. Two capabilities were introduced to carve out its roles,
	// but they did not arrive together:
	//
	//   - CAP_PERFMON (5.8) covers perf_event_open, including pid=-1 for
	//     system-wide profiling.
	//   - CAP_CHECKPOINT_RESTORE (5.9) covers /proc/<pid>/map_files.
	//
	// That one-version gap is the whole reason this is still here. The project
	// documents a floor of kernel 5.8, and on exactly 5.8 CAP_CHECKPOINT_RESTORE
	// does not exist, so dropping CAP_SYS_ADMIN would break symbolization there.
	//
	// On kernel >= 5.9 the minimal working set is:
	//
	//   cap_bpf,cap_perfmon,cap_sys_ptrace,cap_checkpoint_restore+ep
	//
	// Dropping CAP_SYS_ADMIN matters for per-pod and sidecar deployments, where
	// it is the near-root capability that gets a workload rejected. The condition
	// is not "wait for newer kernels" - deployments already target 6.x. It is:
	// raise the documented floor from 5.8 to 5.9+, then verify the minimal set
	// for both --pid and -a runs (-a is the one that exercises
	// perf_event_open(pid=-1)), then drop it here.
	caps := cap.GetProc()
	if err := caps.SetFlag(cap.Effective, true, cap.SYS_ADMIN, cap.BPF, cap.PERFMON, cap.SYS_PTRACE, cap.CHECKPOINT_RESTORE); err != nil {
		return fmt.Errorf("set capabilities: %w", err)
	}

	// Remove memlock limit
	if err := rlimit.RemoveMemlock(); err != nil {
		return fmt.Errorf("remove memlock: %w", err)
	}

	// Translate PID to host namespace and collect labels.
	hostPID, labels, err := a.resolveTarget()
	if err != nil {
		return err
	}
	if a.config.FollowChildren {
		if err := a.startFollowing(hostPID); err != nil {
			return err
		}
		// Some early returns below do not reach cleanup; none may leave
		// the tracker open.
		defer func() {
			if !a.started && a.followCtl != nil {
				_ = a.followCtl.Close()
				a.followSrc, a.followCtl = nil, nil
			}
		}()
	}
	// hostPID replaces config.PID for downstream BPF setup;
	// labels are passed to every profiler constructor.

	// Get CPUs to monitor
	cpus := a.config.CPUs
	if len(cpus) == 0 {
		var err error
		cpus, err = cpuonline.Get()
		if err != nil {
			return fmt.Errorf("get online CPUs: %w", err)
		}
	}

	// Open perf.data writer if --perf-data-output set. Probe HW cycles up
	// front so the writer's attr matches the perf events we'll actually
	// open in the profiler — and pass the same spec into the profiler's
	// constructor below so perf_event_open and the perf.data attr stay
	// in sync. Otherwise consumers see HW/cycles in the header but real
	// SW/cpu-clock samples, and weight attribution silently drifts.
	var profilerEventSpec *perfevent.EventSpec
	if a.config.PerfDataOutput != "" {
		spec, err := perfevent.ProbeHardwareCycles(uint64(a.config.SampleRate))
		if err != nil {
			return fmt.Errorf("probe perf event for perf.data: %w", err)
		}
		log.Printf("perf-agent: perf.data event = %s", spec)
		profilerEventSpec = &spec

		hostname, _ := os.Hostname()
		w, err := perfdata.Open(a.config.PerfDataOutput, perfdata.EventSpec{
			Type:         spec.Type,
			Config:       spec.Config,
			SamplePeriod: spec.SamplePeriod,
			Frequency:    spec.Frequency,
		}, perfdata.MetaInfo{
			Hostname:  hostname,
			OSRelease: readOSRelease(),
			NumCPUs:   uint32(len(cpus)),
		})
		if err != nil {
			return fmt.Errorf("open perf.data: %w", err)
		}
		a.perfDataWriter = w
	}

	if a.perfDataWriter != nil && a.config.KernelStacks {
		if err := a.perfDataWriter.AddKernelMmap(); err != nil {
			log.Printf("perfdata: AddKernelMmap: %v (continuing; kernel symbol resolution may be limited)", err)
		}
	}

	if a.perfDataWriter != nil {
		// Synthesize userspace MMAP2 records from /proc/<pid>/maps so
		// `perf script` / `perf report` can resolve user-space IPs
		// against on-disk binaries. Without these, every userspace
		// frame in the resulting perf.data shows up as [unknown].
		r := procmap.NewResolver()
		if hostPID != 0 && !a.config.FollowChildren {
			emitCommForPID(a.perfDataWriter, hostPID)
			emitUserspaceMmapsForPID(a.perfDataWriter, r, hostPID)
		} else {
			// System-wide: emit COMM + MMAP2 lazily, on the first
			// sample observed per PID. The previous "walk every
			// /proc PID at writer init" pass cost ~30% of
			// perf-agent CPU on a busy host (dogfood iter 9 found
			// kernel /proc/<pid>/maps rendering — show_map_vma,
			// mangle_path, lock_next_vma — dominating the
			// profile). Lazy emission also automatically covers
			// PIDs that exec after capture starts; the eager
			// walk could never see those.
			a.perfDataWriter.OnNewPID = func(pid uint32) {
				emitCommForPID(a.perfDataWriter, int(pid))
				emitUserspaceMmapsForPID(a.perfDataWriter, r, int(pid))
			}
		}
	}

	// Construct the shared symbolizer once. All profilers below share the
	// same instance. chooseSymbolizer picks LocalSymbolizer when no
	// debuginfod URLs are configured, or DebuginfodSymbolizer otherwise.
	sym, err := chooseSymbolizer(a.config, procmap.NewResolver(), slog.Default())
	if err != nil {
		return fmt.Errorf("symbolizer: %w", err)
	}
	// Serialized because sharing is only safe one caller at a time: blazesym
	// holds its caches in RefCell and a concurrent borrow aborts the process
	// from inside Rust. The batch collectors never collided -- they
	// symbolize one after another from the collect path -- but the GPU
	// collector resolves sampled stacks CONTINUOUSLY from its own goroutine
	// while a capture is still running. See symbolize.Serialized.
	//
	// Assigned through a nil check rather than directly: NewSerialized
	// returns a typed nil for a nil input, and a typed nil in an interface
	// field is not nil, which would defeat every `a.symbolizer != nil` below.
	if ser := symbolize.NewSerialized(sym); ser != nil {
		a.symbolizer = ser
	}
	a.kernelSymbolizer = chooseKernelSymbolizer(a.config, slog.Default())

	// Optional /metrics + /debug/pprof endpoint. Started after the
	// kernelSymbolizer is constructed so the handler closure can
	// snapshot live counters; stopped in cleanup() after the
	// symbolizer is closed so a late scrape can't race.
	if a.config.MetricsListen != "" {
		srv, err := startMetricsListener(a.config.MetricsListen, func() symbolize.CountersSnapshot {
			if lks, ok := a.kernelSymbolizer.(*symbolize.LocalKernelSymbolizer); ok {
				return lks.Stats()
			}
			return symbolize.CountersSnapshot{}
		})
		if err != nil {
			return fmt.Errorf("start metrics listener: %w", err)
		}
		a.metricsSrv = srv
		log.Printf("perf-agent: metrics endpoint listening on http://%s/metrics (and /debug/pprof)", srv.addr)
	}

	// Start CPU profiler if enabled
	if a.config.EnableCPUProfile {
		switch a.config.Unwind {
		case "dwarf":
			p, err := dwarfagent.NewProfilerWithMode(
				hostPID,
				a.config.SystemWide,
				cpus,
				a.config.Tags,
				a.config.SampleRate,
				nil, // dwarfagent.Hooks: no observers wired
				dwarfagent.ModeEager,
				labels,
				a.perfDataWriter,
				profilerEventSpec,
				a.symbolizer,
				a.kernelSymbolizer,
				a.config.KernelStacks,
				a.followSrc,
			)
			if err != nil {
				return fmt.Errorf("create DWARF CPU profiler: %w", err)
			}
			a.cpuProfiler = dwarfProfilerAdapter{p}
			if a.config.SystemWide {
				log.Printf("CPU profiler enabled (system-wide, %d Hz, DWARF)", a.config.SampleRate)
			} else {
				log.Printf("CPU profiler enabled (PID: %s, %d Hz, DWARF)", a.pidLogStr(hostPID), a.config.SampleRate)
			}
		case "auto":
			p, err := dwarfagent.NewProfilerWithMode(
				hostPID,
				a.config.SystemWide,
				cpus,
				a.config.Tags,
				a.config.SampleRate,
				nil, // dwarfagent.Hooks: no observers wired
				dwarfagent.ModeLazy,
				labels,
				a.perfDataWriter,
				profilerEventSpec,
				a.symbolizer,
				a.kernelSymbolizer,
				a.config.KernelStacks,
				a.followSrc,
			)
			if err != nil {
				return fmt.Errorf("create DWARF CPU profiler: %w", err)
			}
			a.cpuProfiler = dwarfProfilerAdapter{p}
			if a.config.SystemWide {
				log.Printf("CPU profiler enabled (system-wide, %d Hz, DWARF)", a.config.SampleRate)
			} else {
				log.Printf("CPU profiler enabled (PID: %s, %d Hz, DWARF)", a.pidLogStr(hostPID), a.config.SampleRate)
			}
		default:
			profiler, err := profile.NewProfiler(
				hostPID,
				a.config.SystemWide,
				cpus,
				a.config.Tags,
				a.config.SampleRate,
				labels,
				a.perfDataWriter,
				profilerEventSpec,
				a.symbolizer,
				a.kernelSymbolizer,
				a.config.KernelStacks,
				a.followSrc,
			)
			if err != nil {
				return fmt.Errorf("create CPU profiler: %w", err)
			}
			a.cpuProfiler = profiler
			if a.config.SystemWide {
				log.Printf("CPU profiler enabled (system-wide, %d Hz)", a.config.SampleRate)
			} else {
				log.Printf("CPU profiler enabled (PID: %s, %d Hz)", a.pidLogStr(hostPID), a.config.SampleRate)
			}
		}
	}

	// Start off-CPU profiler if enabled
	if a.config.EnableOffCPUProfile {
		switch a.config.Unwind {
		case "dwarf", "auto":
			p, err := dwarfagent.NewOffCPUProfilerWithHooks(
				hostPID,
				a.config.SystemWide,
				cpus,
				a.config.Tags,
				nil, // hooks
				labels,
				a.symbolizer,
				a.kernelSymbolizer,
				a.config.KernelStacks,
				a.followSrc,
			)
			if err != nil {
				a.cleanup()
				return fmt.Errorf("create DWARF off-CPU profiler: %w", err)
			}
			a.offcpuProfiler = dwarfOffCPUProfilerAdapter{p}
			if a.config.SystemWide {
				log.Println("Off-CPU profiler enabled (system-wide, DWARF)")
			} else {
				log.Printf("Off-CPU profiler enabled (PID: %s, DWARF)", a.pidLogStr(hostPID))
			}
		default:
			profiler, err := offcpu.NewProfiler(
				hostPID,
				a.config.SystemWide,
				a.config.Tags,
				labels,
				a.symbolizer,
				a.kernelSymbolizer,
				a.config.KernelStacks,
				a.followSrc,
			)
			if err != nil {
				a.cleanup()
				return fmt.Errorf("create off-CPU profiler: %w", err)
			}
			a.offcpuProfiler = profiler
			if a.config.SystemWide {
				log.Println("Off-CPU profiler enabled (system-wide)")
			} else {
				log.Printf("Off-CPU profiler enabled (PID: %s)", a.pidLogStr(hostPID))
			}
		}
	}

	// Start PMU monitor if enabled
	if a.config.EnableGPU {
		// Fails loudly rather than degrading. The CUPTI adapter's own
		// failure mode is to fail open and silent, which is right for an
		// adapter the driver loads into every CUDA process -- and wrong for
		// a flag the operator passed on purpose. Inheriting it would make
		// "this run measured no GPU" indistinguishable from "this workload
		// used no GPU".
		p, err := gpuprofile.New(gpuprofile.Config{
			ShimPath:                  a.config.GPUShimPath,
			PID:                       int(hostPID),
			Symbolizer:                a.symbolizer,
			PCSampling:                a.config.GPUPCSampling,
			KeepInstrumentationFrames: a.config.GPUKeepInstrumentationFrames,
			EventRingBytes:            a.config.GPUEventRingBytes,
			StackMemoEntries:          a.config.GPUStackMemoEntries,
			PerExecutionSamples:       a.config.GPUPerExecutionSamples,
			ExecutionsPath:            a.config.GPUExecutionsPath,
			CaptureID:                 a.capture.ID,
			ProtectedPaths:            a.config.outputPaths(),
			Follow:                    a.followSrc,
			Quota:                     a.config.gpuQuota(),
		})
		if err != nil {
			a.cleanup()
			return fmt.Errorf("enable GPU profiling: %w", err)
		}
		a.gpuProfiler = p
		a.gpuStop = p.Stop
		a.gpuQuotaReport = p.FinalQuota
		log.Printf("GPU profiler enabled (PID: %s, shim: %s)", a.pidLogStr(hostPID), a.config.GPUShimPath)
	}

	if a.config.EnablePMU {
		monitor, err := cpu.NewPMUMonitor(
			hostPID,
			a.config.SystemWide,
			cpus,
			a.followSrc,
		)
		if err != nil {
			a.cleanup()
			return fmt.Errorf("create PMU monitor: %w", err)
		}
		a.pmuMonitor = monitor
		if a.followRoot != 0 {
			monitor.SetFollowRoot(a.followRoot)
		}
		if a.config.SystemWide {
			log.Println("PMU monitor enabled (system-wide)")
		} else {
			log.Printf("PMU monitor enabled (PID: %s)", a.pidLogStr(hostPID))
		}
	}

	if a.followCtl != nil {
		// Every profiler has loaded the followed map and subscribed: start
		// delivering lifecycle events.
		a.followCtl.Run()
		log.Printf("follow: delivering process lifecycle events to the profilers")
	}

	a.started = true
	return nil
}

// Stop stops data collection and writes profiles.
func (a *Agent) Stop(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.started {
		return errors.New("agent not started")
	}

	// The follow barrier comes first: from here no lifecycle callback runs
	// and nothing tears down per-process state until cleanup.
	a.freezeFollow()

	var lastErr error

	// Stop GPU collection before slow CPU symbolization and artifact rendering.
	a.stopGPU()
	if a.config.GPUTelemetryReport != nil {
		a.config.GPUTelemetryReport.Stop()
	}
	a.capture.EndedAt = time.Now()
	if a.config.GPUTelemetryReport != nil {
		var err error
		a.gpuReport, err = a.config.GPUTelemetryReport.FinishAt(a.capture.EndedAt)
		if err != nil {
			log.Printf("GPU report: %v", err)
			lastErr = err
		}
	}

	if err := a.capture.Validate(); err != nil {
		log.Printf("Capture metadata unavailable: %v; GPU report omitted", err)
		a.gpuReport = nil
	}
	// CPU/off-CPU drain their maps at Collect; the lifecycle envelope includes
	// setup and can differ slightly from the precise enabled-event interval.
	if a.cpuProfiler != nil {
		a.cpuProfiler.SetCapture(a.capture)
	}
	if a.offcpuProfiler != nil {
		a.offcpuProfiler.SetCapture(a.capture)
	}
	if a.gpuProfiler != nil {
		a.gpuProfiler.SetCapture(a.capture)
	}
	// Export PMU metrics, once collection has ended and every record is in.
	if a.pmuMonitor != nil {
		if err := a.pmuMonitor.Stop(); err != nil {
			log.Printf("PMU metrics may be incomplete: %v", err)
		}
		if len(a.config.MetricsExporters) > 0 {
			if err := a.pmuMonitor.ExportMetrics(ctx, a.config.SystemWide, a.config.MetricsExporters...); err != nil {
				log.Printf("Failed to export metrics: %v", err)
				lastErr = err
			}
		} else {
			// Fall back to console output for backward compatibility
			a.printPMU(a.pmuMonitor)
		}
	}

	// Write CPU profile
	if a.cpuProfiler != nil {
		if a.config.CPUProfileWriter != nil {
			if err := a.cpuProfiler.Collect(a.config.CPUProfileWriter); err != nil {
				log.Printf("Failed to write CPU profile: %v", err)
				lastErr = err
			}
			a.warnFlamegraphNeedsPath(a.config.CPUFlamegraphPath, "CPU")
		} else {
			if err := a.cpuProfiler.CollectAndWrite(a.config.CPUProfilePath); err != nil {
				log.Printf("Failed to write CPU profile: %v", err)
				lastErr = err
			} else if err := a.writeFlamegraph(a.config.CPUProfilePath, a.config.CPUFlamegraphPath, "on-CPU"); err != nil {
				log.Printf("Failed to write CPU flame graph: %v", err)
				lastErr = err
			}
		}
	}

	// Write GPU profile
	if a.gpuProfiler != nil {
		// Stop first: the final drain is what projects the last interval, so
		// counting samples before it reported a capture shorter than one
		// drain interval (2s) as "no GPU activity" and wrote nothing.
		a.stopGPU()
		// A run that attached but saw no GPU work writes nothing and says
		// so. That is not an error -- a CUDA process can legitimately be
		// idle for the window -- but it must not look like a successful
		// capture of an empty profile either.
		if n := a.gpuProfiler.Samples(); n == 0 {
			log.Printf("GPU profile: no GPU activity was observed in this window; " +
				"check the target reached cuInit with CUDA_INJECTION64_PATH set to the same file as --gpu-shim")
		} else if a.config.GPUProfileWriter != nil {
			if err := a.gpuProfiler.Collect(a.config.GPUProfileWriter); err != nil {
				log.Printf("Failed to write GPU profile: %v", err)
				lastErr = err
			}
			a.warnFlamegraphNeedsPath(a.config.GPUFlamegraphPath, "GPU")
		} else {
			if err := a.gpuProfiler.CollectAndWrite(a.config.GPUProfilePath); err != nil {
				log.Printf("Failed to write GPU profile: %v", err)
				lastErr = err
			} else {
				c := a.gpuProfiler.Counts()
				log.Printf("GPU profile written to %s (%d aggregated samples from %d executions, %d projected rows)",
					a.config.GPUProfilePath, c.AggregatedSamples, c.Executions, c.ProjectedRows)
				if a.config.GPUExecutionsPath != "" && c.ExecutionsLogErr == nil {
					log.Printf("GPU executions log written to %s", a.config.GPUExecutionsPath)
				}
				if c.PCLabelsSuppressed > 0 {
					// Not silent: a profile that lost gpu_pc on some samples
					// looks just like one that never had PC sampling there.
					log.Printf("GPU profile: %d PC samples written without gpu_pc after %d distinct values (the cap); their time, gpu_stall and gpu_src_* are kept",
						c.PCLabelsSuppressed, c.DistinctPCLabels)
				}
				if err := a.writeFlamegraph(a.config.GPUProfilePath, a.config.GPUFlamegraphPath, "gpu"); err != nil {
					log.Printf("Failed to write GPU flame graph: %v", err)
					lastErr = err
				}
			}
		}
	}

	// Write off-CPU profile
	if a.offcpuProfiler != nil {
		if a.config.OffCPUProfileWriter != nil {
			if err := a.offcpuProfiler.Collect(a.config.OffCPUProfileWriter); err != nil {
				log.Printf("Failed to write off-CPU profile: %v", err)
				lastErr = err
			}
			a.warnFlamegraphNeedsPath(a.config.OffCPUFlamegraphPath, "off-CPU")
		} else {
			if err := a.offcpuProfiler.CollectAndWrite(a.config.OffCPUProfilePath); err != nil {
				log.Printf("Failed to write off-CPU profile: %v", err)
				lastErr = err
			} else if err := a.writeFlamegraph(a.config.OffCPUProfilePath, a.config.OffCPUFlamegraphPath, "off-CPU"); err != nil {
				log.Printf("Failed to write off-CPU flame graph: %v", err)
				lastErr = err
			}
		}
	}

	return lastErr
}

// writeFlamegraph renders htmlPath from the pprof file just written to
// profilePath. It is a no-op when no flame graph was requested.
//
// Every honest number the page carries is also echoed to the terminal. A
// profile that folded to nothing still produces a page - one that says so -
// and still logs why, because a silently empty flame graph is exactly the
// failure this feature must not add.
func (a *Agent) writeFlamegraph(profilePath, htmlPath, mode string) error {
	if htmlPath == "" {
		return nil
	}
	res, err := flamegraph.FromProfileFile(profilePath, htmlPath, flamegraph.Options{
		Title:        fmt.Sprintf("%s flame graph - %s", mode, filepath.Base(profilePath)),
		GPUTelemetry: a.gpuReport,
		Meta: []flamegraph.MetaItem{
			{Label: "mode", Value: mode},
			{Label: "target", Value: a.targetDescription()},
		},
	})
	if err != nil {
		return err
	}
	log.Printf("Flame graph written to %s (%s across %d samples in %d distinct stacks)",
		htmlPath, flamegraph.FormatValue(res.Total, res.Unit), res.Samples, len(res.Stacks))
	for _, w := range res.Warnings {
		log.Printf("Flame graph note: %s", w)
	}
	return nil
}

// warnFlamegraphNeedsPath says out loud why no flame graph appeared. The
// writer-based options hand the profile to an io.Writer the agent cannot
// re-read, so there is nothing to render from; staying quiet about it would
// look identical to the flag having worked.
func (a *Agent) warnFlamegraphNeedsPath(htmlPath, mode string) {
	if htmlPath == "" {
		return
	}
	log.Printf("No %s flame graph written to %s: this run streams the profile to a writer rather than a file, and the renderer reads the written profile back. Use the path-based profile option to get one.", mode, htmlPath)
}

// targetDescription is the header chip naming what was profiled.
func (a *Agent) targetDescription() string {
	if a.config.SystemWide {
		return "system-wide"
	}
	return fmt.Sprintf("pid %d", a.config.PID)
}

// GetMetrics returns the current PMU metrics snapshot.
func (a *Agent) GetMetrics() (*metrics.MetricsSnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.started {
		return nil, errors.New("agent not started")
	}

	if a.pmuMonitor == nil {
		return nil, errors.New("PMU monitor not enabled")
	}

	return a.pmuMonitor.GetMetricsSnapshot(a.config.SystemWide), nil
}

// Close releases all resources associated with the agent.
func (a *Agent) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.cleanup()
	a.started = false
	return nil
}

// logDebuginfodStats prints the fetch counters when debuginfod symbolization
// was in use.
//
// The counters already existed; nothing printed them, which is why a run that
// spent 82 of its 87 seconds fetching produced six lines of output and no clue
// (issue #109). Fetch counts and bytes are what distinguish "the network was
// slow" from "this build-id is not on any server and we asked 199 times".
func (a *Agent) logDebuginfodStats() {
	// Through the serializing wrapper first: the agent's symbolizer is
	// wrapped in Start(), and a type assertion straight at it would miss,
	// silently returning this function to the state issue #109 describes --
	// the counters existing and nothing printing them.
	inner := a.symbolizer
	if ser, ok := inner.(*symbolize.Serialized); ok {
		inner = ser.Unwrap()
	}
	d, ok := inner.(*debuginfod.Symbolizer)
	if !ok {
		return
	}
	st := d.Stats()
	log.Printf("perf-agent: debuginfod: symbolization took %v over %d call(s) "+
		"[maps %v, symbolize %v; slowest call %v, %d call(s) over 50ms]; "+
		"fetches ok=%d 404=%d err=%d too_slow=%d bytes=%dMB; "+
		"cache hits=%d misses=%d evictions=%d; dispatcher calls=%d skipped_local=%d; "+
		"file_mode addrs=%d fetch_fails=%d local_hits=%d parse_fails=%d",
		time.Duration(st.TotalNs).Round(time.Millisecond), st.Calls,
		time.Duration(st.MappingsNs).Round(time.Millisecond),
		time.Duration(st.SymbolizeNs).Round(time.Millisecond),
		time.Duration(st.SlowestNs).Round(time.Millisecond), st.CallsOver50ms,
		st.FetchSuccessDebuginfo+st.FetchSuccessExecutable,
		st.Fetch404s, st.FetchErrors, st.FetchTooSlow, st.FetchBytesTotal/(1<<20),
		st.CacheHits, st.CacheMisses, st.CacheEvictions,
		st.DispatcherCalls, st.DispatcherSkippedLocal,
		st.FileModeAddrs, st.FileModeFetchFails, st.FileModeLocalHits, st.FileModeParseFails)
}

// logGPUStats prints the GPU consumer's ingestion counters.
//
// Same shape as issue #109: the counters existed in gpuprobe.Stats and
// nothing printed them, so a capture that lost most of its GPU work still
// reported only "GPU profile written to ... (N samples)" and looked like a
// success. N alone cannot distinguish a quiet GPU from a lossy capture.
//
// Record loss, batch sequence gaps and missing CPU attribution have different
// units and can describe the same failure. Never add them into one loss total.
func (a *Agent) logGPUStats() {
	// The final drain settles Dropped; cleanup can reach here without Stop.
	a.stopGPU()
	if a.gpuProfiler == nil {
		return
	}
	st := a.gpuProfiler.Stats()
	logGPUIngestionStats(st)
	// Lost after ingestion, so not in the transport counters: the timeline
	// evicted them before a drain reached them.
	if d := a.gpuProfiler.Dropped(); d.EvictedExecutions+d.EvictedEvents+d.EvictedModules > 0 {
		log.Printf("perf-agent: gpu: LOST %d execution(s), %d event(s), %d module(s) "+
			"evicted from the timeline before a drain reached them -- the profile "+
			"under-reports GPU work. Kernels completed faster than the profiler "+
			"could drain them",
			d.EvictedExecutions, d.EvictedEvents, d.EvictedModules)
	}
}

func logGPUIngestionStats(st gpuprobe.Stats) {
	log.Printf("perf-agent: gpu: batches=%d records=%d sampled_launches=%d "+
		"stacks_resolved=%d stacks_attached=%d",
		st.Batches, st.Records, st.SampledLaunches,
		st.StacksResolved, st.StacksAttached)
	if st.KernelDropped > 0 {
		log.Printf("perf-agent: gpu: LOST in BPF transport: kernel_dropped=%d record(s) (%s) -- "+
			"exec records carry measured GPU time; launch and sampled_launch records carry attribution",
			st.KernelDropped, st.KernelDroppedByKind)
		if st.KernelDroppedByKind.Executions() > 0 {
			log.Printf("perf-agent: gpu: execution records were lost: increase --gpu-ring-bytes for bursts; " +
				"for sustained pressure reduce the launch rate or raise the target's " +
				"PERFAGENT_GPU_SAMPLE_PERIOD (less CPU attribution). A larger ring cannot fix sustained overload")
		}
	}
	if st.KernelDropReadErrors > 0 {
		log.Printf("perf-agent: gpu: drop accounting incomplete: %d BPF counter slot(s) unreadable", st.KernelDropReadErrors)
	}
	if st.SequenceGaps > 0 {
		log.Printf("perf-agent: gpu: sequence_gaps=%d batch(es) never arrived "+
			"(reordered=%d stale=%d); record count unknown; "+
			"may overlap BPF transport losses; not an additional record count",
			st.SequenceGaps, st.SequenceReordered, st.SequenceStale)
	}
	if st.SinkRejected > 0 {
		log.Printf("perf-agent: gpu: sink_rejected=%d event(s) after transport", st.SinkRejected)
	}
	if st.StopDrainedBatches > 0 {
		log.Printf("perf-agent: gpu: final drain delivered %d batch(es) the probes wrote before the stop",
			st.StopDrainedBatches)
	}
	if st.StopUnreadBytes > 0 {
		log.Printf("perf-agent: gpu: stop_unread_bytes=%d ring byte(s) of records accepted before the stop "+
			"were left unread when the final drain timed out; they are in no drop counter", st.StopUnreadBytes)
	}
	if st.StacksEvicted+st.StacksMissing+st.StackLookupFailed+st.SymbolizeFailed+st.StacksUncorrelated+st.StacksProfilerOnly > 0 {
		log.Printf("perf-agent: gpu: CPU attribution incomplete: stacks_evicted=%d stacks_missing=%d "+
			"stack_lookup_failed=%d symbolize_failed=%d stacks_uncorrelated=%d stacks_profiler_only=%d -- "+
			"these counters do not count lost GPU executions",
			st.StacksEvicted, st.StacksMissing, st.StackLookupFailed, st.SymbolizeFailed,
			st.StacksUncorrelated, st.StacksProfilerOnly)
	}
	if st.StacksMissing > 0 {
		log.Printf("perf-agent: gpu: why stacks were missing: stack_map_full=%d stack_walk_empty=%d "+
			"stack_map_update_failed=%d stack_walk_scratch_failed=%d (bpf side counted %d)",
			st.StackMapFull, st.StackWalkEmpty, st.StackMapUpdateFailed, st.StackWalkScratchFailed,
			st.KernelStacksMissing)
	}
	if st.StackMemoHits+st.StackMemoMisses > 0 {
		log.Printf("perf-agent: gpu: stack memo: hits=%d misses=%d expired=%d clears=%d",
			st.StackMemoHits, st.StackMemoMisses, st.StackMemoExpired, st.StackMemoClears)
	}
}

// cleanup releases profiler resources.
func (a *Agent) cleanup() {
	// Close can reach here without Stop: the same follow barrier, before
	// any drain or profiler Close.
	a.freezeFollow()
	a.logDebuginfodStats()
	a.logGPUStats()
	var gpuNotFollowed uint64
	if a.gpuProfiler != nil {
		gpuNotFollowed = a.gpuProfiler.Stats().NotFollowed
	}
	reportProfs := []any{a.cpuProfiler, a.offcpuProfiler, a.gpuProfiler}
	if a.cpuProfiler != nil {
		a.cpuProfiler.Close()
		a.cpuProfiler = nil
	}
	// Close perf.data after the CPU profiler so any in-flight ringbuf
	// samples (dwarfagent fan-out) land before we patch the file header.
	if a.perfDataWriter != nil {
		if err := a.perfDataWriter.Close(); err != nil {
			log.Printf("perf-agent: close perf.data: %v", err)
		}
		a.perfDataWriter = nil
	}
	if a.offcpuProfiler != nil {
		a.offcpuProfiler.Close()
		a.offcpuProfiler = nil
	}
	if a.gpuProfiler != nil {
		a.gpuProfiler.Close()
		a.gpuProfiler = nil
	}
	if a.pmuMonitor != nil {
		a.pmuMonitor.Close()
		a.pmuMonitor = nil
	}
	// The profilers have joined their workers: the report is final.
	// The quota report is read only now: the GPU profiler's Close stopped
	// the grant and enroll endpoints and the death watcher, so it includes
	// every decision and death up to the end.
	var gpuWorkers []string
	if a.gpuQuotaReport != nil {
		if q := a.gpuQuotaReport(); q != nil {
			gpuWorkers = q.Lines()
		}
	}
	a.logFollowReport(gpuNotFollowed, gpuWorkers, reportProfs)
	// The tracker last among the capture objects: every profiler above
	// loaded its followed map.
	if a.followCtl != nil {
		if err := a.followCtl.Close(); err != nil {
			log.Printf("follow: close: %v", err)
		}
		a.followSrc, a.followCtl = nil, nil
	}
	// Close the symbolizer last — profilers above may have been using it
	// up until their own Close() calls completed.
	if a.symbolizer != nil {
		_ = a.symbolizer.Close()
		a.symbolizer = nil
	}
	if a.kernelSymbolizer != nil {
		// Surface kernel-symbolizer counters so operators see
		// fallback engagement and frame drops at end-of-run
		// without having to scrape a /metrics endpoint.
		if lks, ok := a.kernelSymbolizer.(*symbolize.LocalKernelSymbolizer); ok {
			log.Printf("%s", lks.Stats())
		}
		_ = a.kernelSymbolizer.Close()
		a.kernelSymbolizer = nil
	}
	// Stop the metrics endpoint after the symbolizer is gone — a
	// late scrape during shutdown would otherwise see post-Close
	// counter state, which is harmless but adds confusion.
	stopMetricsListener(a.metricsSrv)
	a.metricsSrv = nil
}

// readOSRelease reads the running kernel release from
// /proc/sys/kernel/osrelease (a single-line file). Used to populate the
// HEADER_OSRELEASE feature section in the perf.data header. Returns
// "unknown" if the file can't be read.
func readOSRelease() string {
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(data))
}

// Config returns a copy of the agent's configuration.
func (a *Agent) Config() Config {
	return *a.config
}

// emitCommForPID reads /proc/<pid>/comm and writes a PERF_RECORD_COMM.
// Best-effort: returns silently if /proc/<pid>/comm is unreadable
// (process exited, restricted) — without COMM `perf script` shows
// the bare numeric pid in place of the process name, but the
// kernel-side samples are still attributed by pid.
//
// Emitted for every PID we walk, including kernel threads:
// kthreads (kvm-pit, vhost-*, kworker/*) have empty cmdline but a
// valid comm; without this record, kernel-stacks samples drawn from
// them appear with no name in `perf script` output.
func emitCommForPID(w *perfdata.Writer, pid int) {
	body, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return
	}
	comm := strings.TrimSpace(string(body))
	if comm == "" {
		return
	}
	w.AddComm(perfdata.CommRecord{
		Pid:  uint32(pid),
		Tid:  uint32(pid),
		Comm: comm,
	})
}

// emitUserspaceMmapsForPID writes PERF_RECORD_MMAP2 entries to w for
// every executable mapping in /proc/<pid>/maps, sourced via the given
// procmap.Resolver (which also attaches build-ids from
// .note.gnu.build-id sections). Best-effort: errors are logged and
// the perf.data writer continues; symbol resolution will be partial
// for any pid we couldn't enumerate.
//
// Does NOT emit COMM — callers that want both should call
// emitCommForPID first (perf convention: COMM before MMAP2 for the
// same pid).
func emitUserspaceMmapsForPID(w *perfdata.Writer, r *procmap.Resolver, pid int) {
	mappings, err := r.Mappings(uint32(pid))
	if err != nil {
		log.Printf("perfdata: enumerate userspace mappings for pid %d: %v (continuing; perf.data userspace symbols may be [unknown])", pid, err)
		return
	}
	user := make([]perfdata.UserspaceMapping, 0, len(mappings))
	for _, m := range mappings {
		if !m.IsExec {
			continue
		}
		var bid []byte
		if m.BuildID != "" {
			if b, err := hex.DecodeString(m.BuildID); err == nil {
				bid = b
			}
		}
		user = append(user, perfdata.UserspaceMapping{
			Start:   m.Start,
			Len:     m.Limit - m.Start,
			Pgoff:   m.Offset,
			Path:    m.Path,
			BuildID: bid,
		})
	}
	w.AddUserspaceMmaps(pid, user)
}
