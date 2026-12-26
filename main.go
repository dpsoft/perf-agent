package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dpsoft/perf-agent/gpu/execlog"
	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/metrics"
	"github.com/dpsoft/perf-agent/perfagent"

	// Registering the interpreter unwinders is a BINARY's decision, not a
	// library's: which languages this build can walk is a property of what was
	// linked, and a library that registered them behind the caller's back would
	// make that invisible. unwind/interp/modules is the single place that names
	// any of them; see unwind/interp for where a new one goes.
	_ "github.com/dpsoft/perf-agent/unwind/interp/modules"
)

var (
	flagProfile        = flag.Bool("profile", false, "Enable CPU profiling with stack traces")
	flagOffCpu         = flag.Bool("offcpu", false, "Enable off-CPU profiling with stack traces")
	flagPMU            = flag.Bool("pmu", false, "Enable PMU hardware counters (cycles, instructions, cache misses)")
	flagPID            = flag.Int("pid", 0, "Target process ID to monitor")
	flagAll            = flag.Bool("a", false, "System-wide profiling (all processes)")
	flagFollowChildren = flag.Bool("follow-children", false, "Also profile every descendant of --pid, including processes it starts during the capture")
	flagGPUMaxWorkers  = flag.String("gpu-max-workers", "",
		"With --follow-children --gpu: let at most N, or P%, of the followed workers activate GPU profiling; the rest stay dormant. Workers must run the shim with PERFAGENT_GPU_ACTIVATION=grant")
	flagGPUMaxWorkersMin    = flag.Int("gpu-max-workers-min", 0, "With --gpu-max-workers=P%: never allow fewer than this many workers")
	flagGPUMaxWorkersMax    = flag.Int("gpu-max-workers-max", 0, "With --gpu-max-workers=P%: never allow more than this many workers (0: no bound)")
	flagGPUMaxWorkersLedger = flag.Int("gpu-max-workers-ledger", 0, "With --gpu-max-workers: how many worker records the quota keeps, 1-65536 (default 4096)")
	flagPerPID              = flag.Bool("per-pid", false, "Show per-PID breakdown (only with -a --pmu)")
	flagDuration            = flag.Duration("duration", 10*time.Second, "Collection duration")
	flagSampleRate          = flag.Int("sample-rate", 99, "CPU profiling sample rate in Hz")
	flagProfileOutput       = flag.String("profile-output", "", "Output path for CPU profile (default: auto-generated)")
	flagOffcpuOutput        = flag.String("offcpu-output", "", "Output path for off-CPU profile (default: auto-generated)")
	flagGPU                 = flag.Bool("gpu", false,
		"Enable GPU profiling alongside --profile/--offcpu. The target must ALREADY have loaded "+
			"the CUPTI adapter through CUDA_INJECTION64_PATH: injection happens during cuInit and "+
			"cannot be added to a live process, so set that variable before starting the workload "+
			"(this is what Parca and OpenTelemetry's profilers require too). Needs --gpu-shim")
	flagGPUShim = flag.String("gpu-shim", "",
		"The CUPTI adapter the target loaded. Must be the SAME FILE it mapped: the uprobe attaches "+
			"by inode, so identical bytes at another path is a different target and nothing is captured")
	flagGPUOutput    = flag.String("gpu-output", "", "Output path for GPU profile (default: auto-generated)")
	flagGPUStackMemo = flag.Int("gpu-stack-memo", 0,
		"Entries in the memo of symbolized GPU launch stacks (0 keeps the default of 4096; "+
			"-1 disables it and symbolizes every sampled launch). A memoized stack is trusted for 2s")
	flagGPURingBytes = flag.Int("gpu-ring-bytes", 0,
		"Size of the BPF event ringbuf for --gpu, in bytes (rounded up to a "+
			"power-of-two page multiple; 0 keeps the 4MB default). Lowering "+
			"PERFAGENT_GPU_SAMPLE_PERIOD in the target multiplies the event rate, "+
			"and the records that overflow carry the GPU time itself, so an "+
			"undersized buffer SHRINKS the profile. Check the 'gpu: LOST' line")
	flagGPUPerExecSamples = flag.Bool("gpu-per-execution-samples", false,
		"Keep one GPU pprof sample per kernel execution, each labelled gpu_correlation, as before "+
			"the GPU profile was aggregated by default. Memory then grows with the number of kernels")
	flagGPUExecutionsOutput = flag.String("gpu-executions-output", "",
		"With --gpu, also write the per-execution detail of the aggregated GPU profile "+
			"(aggregated sample, correlation id, value) to this file; written incrementally")
	flagPMUOutput  = flag.String("pmu-output", "", "Output path for PMU metrics (default: stdout)")
	flagFlamegraph = flag.String("flamegraph-output", "",
		"Also write a self-contained interactive HTML flame graph of the profile. "+
			"Pass a path, or 'auto' to name it like the other outputs "+
			"({process}-{timestamp}-{on-cpu|off-cpu}.html). With both --profile and "+
			"--offcpu or --gpu, only 'auto' is accepted: one path cannot name several graphs.")
	flagPerfDataOutput = flag.String("perf-data-output", "",
		"Write a kernel-format perf.data file alongside the pprof output. "+
			"Consumable by perf script, perf report, create_llvm_prof (AutoFDO PGO), "+
			"FlameGraph, hotspot, etc.")
	flagUnwind         = flag.String("unwind", "auto", "Stack unwinding strategy: fp | dwarf | auto (auto → dwarf)")
	flagTags           tagFlags
	flagDebuginfodURLs urlFlags
	flagSymbolCacheDir = flag.String("symbol-cache-dir", "",
		"Directory for debuginfod-fetched artifacts. Default: /tmp/perf-agent-debuginfod.")
	flagSymbolCacheMax = flag.Int64("symbol-cache-max", 0,
		"Maximum size of the debuginfod cache in bytes. Default: 2 GiB.")
	flagSymbolFetchTimeout = flag.Duration("symbol-fetch-timeout", 0,
		"Per-artifact debuginfod fetch timeout. Default: 5s.")
	flagSymbolFailClosed = flag.Bool("symbol-fail-closed", false,
		"Refuse to symbolize a mapping whose debuginfod fetch failed (no fallback to local).")
	flagKernelStacks = flag.Bool("kernel-stacks", false,
		"Enable kernel-mode stack capture and symbolization (default: off).")
	flagMetricsListen = flag.String("metrics-listen", "",
		"If non-empty, expose /metrics (Prometheus text format) and "+
			"/debug/pprof on this address (e.g. 127.0.0.1:7777). Default: off.")
)

// tagFlags is a custom flag type for collecting multiple --tag key=value arguments
type tagFlags []string

func (t *tagFlags) String() string {
	return strings.Join(*t, ",")
}

func (t *tagFlags) Set(value string) error {
	if !strings.Contains(value, "=") {
		return fmt.Errorf("tag must be in key=value format")
	}
	*t = append(*t, value)
	return nil
}

// urlFlags collects multiple --debuginfod-url arguments.
type urlFlags []string

func (u *urlFlags) String() string { return strings.Join(*u, ",") }
func (u *urlFlags) Set(v string) error {
	if v == "" {
		return errors.New("debuginfod URL must not be empty")
	}
	*u = append(*u, v)
	return nil
}

func init() {
	// Register long form for -a flag
	flag.BoolVar(flagAll, "all", false, "System-wide profiling (all processes)")
	// Register --tag flag for profile metadata
	flag.Var(&flagTags, "tag", "Add tag to profile (repeatable, format: key=value)")
	// Register --debuginfod-url flag for debuginfod server URLs
	flag.Var(&flagDebuginfodURLs, "debuginfod-url",
		"Add a debuginfod server URL (repeatable); turns on network symbolization.")
	// Network symbolization is opt-in: DEBUGINFOD_URLS alone does not turn it
	// on, because distributions set it for users who never asked for a
	// capture to wait on downloads. Issue #111.
	flag.BoolVar(&flagDebuginfod, "debuginfod", false,
		"Fetch debug info from the servers in DEBUGINFOD_URLS during symbolization.")
	// Declines network symbolization outright, beating --debuginfod and
	// --debuginfod-url: for a wrapper script that adds those and a caller who
	// must not reach the network. A separate flag rather than
	// --debuginfod-url='' because an empty value stays an ERROR: a script
	// writing --debuginfod-url="$URL" with URL unset should be told, not
	// silently downgraded to local symbols.
	// Fills the symbol cache for --pid or -a with no capture waiting on it,
	// then exits: for debuginfo too large to arrive within a capture's fetch
	// budget, which a capture skips. Issue #224.
	flag.BoolVar(&flagDebuginfodPrefetch, "debuginfod-prefetch", false,
		"Download debuginfo for --pid or -a into the symbol cache, without a time budget, then exit. Needs --debuginfod or --debuginfod-url.")
	flag.BoolVar(&flagNoDebuginfod, "no-debuginfod", false,
		"Never fetch debug info over the network, whatever else is given.")
}

var flagNoDebuginfod, flagDebuginfod, flagDebuginfodPrefetch bool

var pmuFile *os.File

func main() {
	flag.Parse()
	if flagDebuginfodPrefetch {
		if gpuTelemetryEnabled() {
			fmt.Fprintln(os.Stderr, "perf-agent: GPU telemetry cannot be combined with --debuginfod-prefetch")
			os.Exit(2)
		}
		os.Exit(runPrefetch())
	}
	if err := validateGPUSampleFlags(); err != nil {
		fmt.Fprintln(os.Stderr, "perf-agent:", err)
		os.Exit(2)
	}
	profiling := *flagProfile || *flagOffCpu || *flagGPU || *flagPMU
	if err := validateTelemetryFlags(profiling); err != nil {
		fmt.Fprintln(os.Stderr, "perf-agent:", err)
		os.Exit(2)
	}
	if gpuTelemetryEnabled() {
		os.Exit(runCapture())
	}
	runLegacyCapture()
}

func runLegacyCapture() {
	// Build options from flags
	opts := buildOptions()

	// Create agent
	agent, err := perfagent.New(opts...)
	if err != nil {
		log.Fatalf("Failed to create agent: %v", err)
	}
	defer func() {
		if err := agent.Close(); err != nil {
			log.Printf("Error closing agent: %v", err)
		}
	}()

	// Setup context with cancellation
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start the agent
	if err := agent.Start(ctx); err != nil {
		log.Fatalf("Failed to start agent: %v", err)
	}

	// Setup signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Wait for duration or signal
	fmt.Printf("Collecting data for %v (Ctrl+C to stop early)...\n", *flagDuration)

	select {
	case <-time.After(*flagDuration):
		fmt.Println("Collection duration completed")
	case sig := <-sigChan:
		fmt.Printf("\nReceived signal: %s\n", sig)
	}

	// Stop and collect results
	if err := agent.Stop(ctx); err != nil {
		log.Printf("Error stopping agent: %v", err)
	}

	if pmuFile != nil {
		_ = pmuFile.Close()
	}

	fmt.Println("Exiting program.")
}

// externalOutputs are the files main writes itself during a capture: PMU
// metrics at pmuPath, already resolved, and GPU telemetry with its
// continuous-mode rotations.
func externalOutputs(pmuPath string) []string {
	var paths []string
	if *flagPMU && pmuPath != "" {
		paths = append(paths, pmuPath)
	}
	if t := *flagGPUTelemetryOutput; t != "" {
		paths = append(paths, t)
		if *flagContinuous {
			paths = append(paths, t+".1", t+".2")
		}
	}
	return paths
}

// validateGPUSampleFlags rejects the GPU sample-shape flags without --gpu,
// where they would otherwise be silently ignored.
func validateGPUSampleFlags() error {
	if *flagGPU {
		return nil
	}
	if *flagGPUExecutionsOutput != "" {
		return errors.New("--gpu-executions-output requires --gpu")
	}
	if *flagGPUPerExecSamples {
		return errors.New("--gpu-per-execution-samples requires --gpu")
	}
	return nil
}

// pmuExporter writes PMU metrics to w: as JSON when path ends in .json,
// otherwise as the console text.
func pmuExporter(path string, perPID bool, w io.Writer) metrics.Exporter {
	if filepath.Ext(path) == ".json" {
		return &metrics.PMUJSONExporter{Writer: w}
	}
	e := metrics.NewConsoleExporter(perPID)
	e.Writer = w
	return e
}

// pmuOutputPath is the file PMU metrics are written to, with an automatic
// name resolved, or "" when they go to stdout or PMU is off.
func pmuOutputPath() string {
	if !*flagPMU || *flagPMUOutput == "" {
		return ""
	}
	if *flagPMUOutput == "auto" {
		// Process and minute only: it can name a file that already exists.
		return generateOutputName(*flagPID, *flagAll, "pmu", "txt")
	}
	return *flagPMUOutput
}

// checkExecutionsOffPMU rejects a GPU executions log at pmuPath, the PMU
// output as it will be created. It must run before that file is created:
// the agent validates its outputs only later, after the PMU file has
// already been truncated.
func checkExecutionsOffPMU(pmuPath string) error {
	exec := *flagGPUExecutionsOutput
	if !*flagGPU || exec == "" || pmuPath == "" {
		return nil
	}
	if execlog.SameDestination(exec, pmuPath) {
		return fmt.Errorf("--gpu-executions-output %s is also the PMU output", exec)
	}
	return nil
}

// runPrefetch is the --debuginfod-prefetch mode: no BPF, no profile, just the
// downloads a capture of the same target would have skipped.
func runPrefetch() int {
	if *flagPID != 0 && *flagAll {
		fmt.Fprintln(os.Stderr, "perf-agent: --pid and -a/--all are mutually exclusive")
		return 2
	}
	var opts []perfagent.Option
	switch {
	case *flagAll:
		opts = append(opts, perfagent.WithSystemWide())
	case *flagPID != 0:
		opts = append(opts, perfagent.WithPID(*flagPID))
	default:
		fmt.Fprintln(os.Stderr, "perf-agent: --debuginfod-prefetch needs --pid or -a/--all")
		return 2
	}
	if flagNoDebuginfod {
		fmt.Fprintln(os.Stderr, "perf-agent: --debuginfod-prefetch with --no-debuginfod has nothing to do")
		return 2
	}
	if flagDebuginfod {
		opts = append(opts, perfagent.WithDebuginfodFromEnv())
	}
	for _, u := range flagDebuginfodURLs {
		opts = append(opts, perfagent.WithDebuginfodURL(u))
	}
	if *flagSymbolCacheDir != "" {
		opts = append(opts, perfagent.WithSymbolCacheDir(*flagSymbolCacheDir))
	}
	if *flagSymbolCacheMax > 0 {
		opts = append(opts, perfagent.WithSymbolCacheMaxBytes(*flagSymbolCacheMax))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	start := time.Now()
	res, err := perfagent.PrefetchDebuginfo(ctx, opts...)
	if err != nil && res.Processes == 0 {
		fmt.Fprintf(os.Stderr, "perf-agent: %v\n", err)
		return 1
	}
	fmt.Printf("prefetch: %d process(es) read (%d unreadable); %d binaries already had debug info; "+
		"fetched %d (%.1fMB), %d not on the server, %d failed, in %v\n",
		res.Processes, res.Unreadable, res.AlreadyLocal,
		res.Fetched, float64(res.Bytes)/1e6, res.NotFound, res.Failed, time.Since(start).Round(time.Second))
	if err != nil {
		fmt.Fprintf(os.Stderr, "perf-agent: %v\n", err)
		return 1
	}
	return 0
}

// gpuMaxWorkersOptions turns the --gpu-max-workers flags into options. The
// rest of the checks (it needs --follow-children and --gpu) are the agent's.
func gpuMaxWorkersOptions(spec string, minN, maxN, ledger int) ([]perfagent.Option, error) {
	if spec == "" {
		if minN != 0 || maxN != 0 {
			return nil, errors.New("--gpu-max-workers-min and --gpu-max-workers-max need --gpu-max-workers")
		}
		if ledger != 0 {
			return nil, errors.New("--gpu-max-workers-ledger needs --gpu-max-workers")
		}
		return nil, nil
	}
	l, err := gpuquota.ParseLimit(spec, minN, maxN)
	if err != nil {
		return nil, err
	}
	var opts []perfagent.Option
	if l.Count > 0 {
		opts = append(opts, perfagent.WithGPUMaxWorkers(l.Count))
	} else {
		opts = append(opts, perfagent.WithGPUMaxWorkersPercent(l.Percent, l.Min, l.Max))
	}
	if ledger != 0 {
		opts = append(opts, perfagent.WithGPUMaxWorkersLedger(ledger))
	}
	return opts, nil
}

func buildOptions() []perfagent.Option {
	var opts []perfagent.Option

	// Target selection
	if *flagAll {
		opts = append(opts, perfagent.WithSystemWide())
	} else if *flagPID != 0 {
		opts = append(opts, perfagent.WithPID(*flagPID))
	} else {
		log.Fatal("Either --pid or -a/--all is required")
	}
	// Passed whatever the target, so -a with it is refused, not ignored.
	if *flagFollowChildren {
		opts = append(opts, perfagent.WithFollowChildren())
	}
	quotaOpts, err := gpuMaxWorkersOptions(*flagGPUMaxWorkers, *flagGPUMaxWorkersMin, *flagGPUMaxWorkersMax, *flagGPUMaxWorkersLedger)
	if err != nil {
		log.Fatal(err)
	}
	opts = append(opts, quotaOpts...)

	// Validate mutually exclusive
	if *flagPID != 0 && *flagAll {
		log.Fatal("--pid and -a/--all are mutually exclusive")
	}

	// Profiling modes
	if !*flagProfile && !*flagPMU && !*flagOffCpu && !*flagGPU {
		log.Fatal("At least one of --profile, --offcpu, --gpu, or --pmu must be specified")
	}

	// Caught here rather than at attach time so the message names the flag
	// the operator forgot, not an empty path deep in the GPU pipeline.
	if *flagGPU && *flagGPUShim == "" {
		log.Fatal("--gpu requires --gpu-shim: it names the adapter the target loaded through " +
			"CUDA_INJECTION64_PATH, and the uprobe attaches to that file's inode")
	}
	if *flagGPUShim != "" && !*flagGPU {
		log.Fatal("--gpu-shim is only meaningful with --gpu")
	}

	// --flamegraph-output names at most one file, so with both stack
	// profiling modes on it can only be "auto". Silently rendering one mode
	// and dropping the other would leave a plausible-looking graph that is
	// missing half the run.
	stackModes := 0
	for _, on := range []bool{*flagProfile, *flagOffCpu, *flagGPU} {
		if on {
			stackModes++
		}
	}
	if *flagFlamegraph != "" && *flagFlamegraph != "auto" && stackModes > 1 {
		log.Fatal("--flamegraph-output with an explicit path cannot serve more than one of " +
			"--profile, --offcpu and --gpu; use --flamegraph-output auto, or run one mode at a time")
	}
	if *flagFlamegraph != "" && stackModes == 0 {
		log.Fatal("--flamegraph-output requires --profile, --offcpu or --gpu; there is no stack profile to render")
	}

	if *flagProfile {
		outputPath := *flagProfileOutput
		if outputPath == "" {
			outputPath = generateOutputName(*flagPID, *flagAll, "on-cpu", "pb.gz")
		}
		opts = append(opts, perfagent.WithCPUProfile(outputPath))

		if path := flamegraphPath(*flagFlamegraph, "on-cpu"); path != "" {
			opts = append(opts, perfagent.WithCPUFlamegraph(path))
		}

		if *flagPerfDataOutput != "" {
			opts = append(opts, perfagent.WithPerfDataOutput(*flagPerfDataOutput))
		}
	}

	if *flagOffCpu {
		outputPath := *flagOffcpuOutput
		if outputPath == "" {
			outputPath = generateOutputName(*flagPID, *flagAll, "off-cpu", "pb.gz")
		}
		opts = append(opts, perfagent.WithOffCPUProfile(outputPath))

		if path := flamegraphPath(*flagFlamegraph, "off-cpu"); path != "" {
			opts = append(opts, perfagent.WithOffCPUFlamegraph(path))
		}
	}

	// Resolved once, so the GPU executions log is checked against, and kept
	// off, the exact file that gets written. Checked here, before the PMU
	// output is created and truncated below.
	pmuPath := pmuOutputPath()
	if err := checkExecutionsOffPMU(pmuPath); err != nil {
		log.Fatal(err)
	}

	if *flagGPU {
		outputPath := *flagGPUOutput
		if outputPath == "" {
			outputPath = generateOutputName(*flagPID, *flagAll, "gpu", "pb.gz")
		}
		opts = append(opts,
			perfagent.WithGPU(*flagGPUShim),
			perfagent.WithGPUProfilePath(outputPath),
		)
		if *flagGPURingBytes > 0 {
			opts = append(opts, perfagent.WithGPUEventRingBytes(*flagGPURingBytes))
		}
		if *flagGPUStackMemo != 0 {
			opts = append(opts, perfagent.WithGPUStackMemoEntries(*flagGPUStackMemo))
		}
		if *flagGPUPerExecSamples {
			opts = append(opts, perfagent.WithGPUPerExecutionSamples())
		}
		if *flagGPUExecutionsOutput != "" {
			opts = append(opts, perfagent.WithGPUExecutionsOutput(*flagGPUExecutionsOutput),
				perfagent.WithExternalOutputs(externalOutputs(pmuPath)...))
		}

		if path := flamegraphPath(*flagFlamegraph, "gpu"); path != "" {
			opts = append(opts, perfagent.WithGPUFlamegraph(path))
		}
	}

	if *flagPMU {
		opts = append(opts, perfagent.WithPMU())
		var w io.Writer = os.Stdout
		if pmuPath != "" {
			f, err := os.Create(pmuPath)
			if err != nil {
				log.Fatalf("Failed to create PMU output file: %v", err)
			}
			pmuFile = f
			w = f
			fmt.Printf("PMU metrics will be written to %s\n", pmuPath)
		}
		opts = append(opts, perfagent.WithMetricsExporter(pmuExporter(pmuPath, *flagPerPID, w)))
	}

	// Per-PID validation
	if *flagPerPID {
		if !*flagAll {
			log.Fatal("--per-pid requires -a/--all")
		}
		if !*flagPMU {
			log.Fatal("--per-pid is only valid with --pmu")
		}
		opts = append(opts, perfagent.WithPerPID())
	}

	// Sample rate
	opts = append(opts, perfagent.WithSampleRate(*flagSampleRate))

	// Tags
	if len(flagTags) > 0 {
		opts = append(opts, perfagent.WithTags(flagTags...))
	}

	// Debuginfod / symbol-cache options.
	//
	// Passing --no-debuginfod with either way of turning it on is a
	// contradiction the user should hear about rather than have resolved
	// silently in either direction.
	switch {
	case flagNoDebuginfod && (flagDebuginfod || len(flagDebuginfodURLs) > 0):
		fmt.Fprintln(os.Stderr, "perf-agent: --no-debuginfod contradicts --debuginfod and --debuginfod-url; pick one")
		os.Exit(2)
	case flagNoDebuginfod:
		opts = append(opts, perfagent.WithoutDebuginfod())
	default:
		if flagDebuginfod {
			opts = append(opts, perfagent.WithDebuginfodFromEnv())
		}
		for _, u := range flagDebuginfodURLs {
			opts = append(opts, perfagent.WithDebuginfodURL(u))
		}
	}
	if *flagSymbolCacheDir != "" {
		opts = append(opts, perfagent.WithSymbolCacheDir(*flagSymbolCacheDir))
	}
	if *flagSymbolCacheMax > 0 {
		opts = append(opts, perfagent.WithSymbolCacheMaxBytes(*flagSymbolCacheMax))
	}
	if *flagSymbolFetchTimeout > 0 {
		opts = append(opts, perfagent.WithSymbolFetchTimeout(*flagSymbolFetchTimeout))
	}
	if *flagSymbolFailClosed {
		opts = append(opts, perfagent.WithSymbolFailClosed())
	}
	if *flagKernelStacks {
		opts = append(opts, perfagent.WithKernelStacks())
	}

	// Metrics endpoint (Prometheus + /debug/pprof) for live
	// observability — roadmap #3.
	if *flagMetricsListen != "" {
		opts = append(opts, perfagent.WithMetricsListen(*flagMetricsListen))
	}

	// Unwinding strategy
	if *flagUnwind != "" {
		opts = append(opts, perfagent.WithUnwind(*flagUnwind))
	}

	return opts
}

// flamegraphPath resolves --flamegraph-output for one profiling mode.
// "auto" follows the same naming convention as the other outputs, which is
// also what --pmu-output auto does; an explicit path is used verbatim, and
// buildOptions has already rejected the one case where that is ambiguous.
func flamegraphPath(flagValue, suffix string) string {
	switch flagValue {
	case "":
		return ""
	case "auto":
		return generateOutputName(*flagPID, *flagAll, suffix, "html")
	default:
		return flagValue
	}
}

func generateOutputName(pid int, systemWide bool, suffix, ext string) string {
	timestamp := time.Now().Format("200601021504")
	if systemWide {
		return fmt.Sprintf("%s-%s.%s", timestamp, suffix, ext)
	}
	procName := readProcessName(pid)
	return fmt.Sprintf("%s-%s-%s.%s", procName, timestamp, suffix, ext)
}

func readProcessName(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return fmt.Sprintf("pid%d", pid)
	}
	return strings.TrimSpace(string(data))
}
