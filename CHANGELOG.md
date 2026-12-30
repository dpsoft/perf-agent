# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- `--pmu` counts branch misses, and prints branch misses per 1K
  instructions.
- `--pmu` opens the counters as one group per CPU, so IPC and misses per
  1K instructions come from the same slices. When the kernel multiplexes
  a counter, its line shows the count scaled to the whole time it was
  enabled and the share of that time it ran.
- `--pmu-output <file>.json` writes the counters as JSON: per process,
  each event's status, count, estimate and coverage, the ratios, and what
  was lost. See docs/output.md.
- `perf-agent-mcp`: `capture` takes `pmu` among its `modes`, and the new
  `counters` tool reads a capture's hardware counters (IPC, cycles,
  instructions, cache and branch misses per process). An agent can quote
  them as claims at scope `process`, checked like profile figures; an
  unavailable or incomplete figure cannot be claimed. See docs/mcp.md.

### Changed
- `--pmu` no longer prints 0 for a counter it could not measure. An event
  the CPU cannot count prints `not available (<reason>)`, and the others
  still count; before, one unsupported event turned all of them off. Lost
  slices are reported on an `Incomplete:` line instead of being silently
  dropped, and counts no longer travel through the ring buffer, so a full
  ring cannot lose them.

### Fixed
- `--pmu` no longer charges a process for hardware counts it did not run
  through. After a counter read failed, the next good read charged
  everything counted across the gap to the process switching out, and the
  first read on each CPU charged everything since the counters were opened.
  Such slices are now unmeasured and charge nothing.
- `--pmu` output is final when it is printed or exported: collection stops
  first, and the records still in the ring buffer are read. Before, the
  last records were lost, and reading the metrics while the reader was
  still writing them could crash the agent.

## [1.7.0] - 2026-12-15

A performance release for GPU profiling. `gpu-cuda-profile` merges
executions with the same stack into one sample, its launch cache no longer
loses CPU stacks at high kernel rates, and joining launches to executions
costs less. In one test, 64 processes launching about 30,000 kernels a
second for 20 s (3 runs each), against 1.6.0:
- CPU time in user mode: 5.85 s → 2.60 s (−56%);
- CPU time in kernel mode: 1.40 s → 1.09 s (−22%);
- peak RSS: 941 MB → 283 MB (−70%);
- largest live heap: 538 MB → 141 MB (−74%);
- launches that lost their CPU stack: 565 to 34,269 per run → none;
- samples written: about 580,000 → 128.

The kernel floor is unchanged: Linux 6.2 and later (6.5 for
`--gpu-max-workers`).

### Changed

- The GPU launch cache finds a launch by its correlation through a window per
  process, indexed by the value's offset from the oldest live one, instead of
  hashing correlation strings in a map. Values that cannot go in a window
  (not canonical decimal, out of order, or far apart) still use the map, and
  a window's memory follows its live launches. With 64 processes launching
  about 30,000 kernels a second (3 runs), `gpu-cuda-profile` used about 30%
  less CPU time in user mode and 16% less peak memory. The time spent putting
  launches in the cache fell by about three quarters.

- A GPU timeline snapshot counts its matched launches on the launch cache's
  own slots instead of in a set of correlation strings, and copies its exact
  joins' launches into one allocation instead of one each. In the same test,
  the time `gpu-cuda-profile` spent in snapshots fell by about 40% (0.44 s to
  0.25 s); memory was unchanged.

- `gpu-cuda-profile` merges executions with the same stack and labels into one
  sample, as perf-agent already does, so its memory grows with distinct stacks
  rather than with kernels. Totals and flame graphs are unchanged. In one test,
  64 processes launching about 30,000 kernels a second for 20 s (3 runs):
  - samples written: about 600,000 → 128;
  - peak RSS: about 1.09 GB → 335 MB;
  - CPU time in user mode: down by about a third.
  `-per-execution-samples` restores the previous shape: one sample per
  execution, each labelled `gpu_correlation`, for `pprof -tagfocus`.

### Fixed

- `gpu-cuda-profile` and perf-agent's GPU profiler no longer lose CPU stacks
  at very high launch rates. When the launch cache fills with launches still
  waiting for their execution, it doubles in size, up to 16 times its default
  (1,048,576 launches), instead of evicting them. With 64 processes launching
  about 30,000 kernels a second, the lost launches went from hundreds or
  thousands per run to none, and peak memory rose by about 5% (roughly 1.0 GB
  to 1.06 GB). Above the ceiling the loss is still reported, now naming the
  capacity it happened at.
  ([#290](https://github.com/dpsoft/perf-agent/issues/290))

## [1.6.0] - 2026-12-14

A feature release. perf-agent can follow a process tree (`--follow-children`)
and cap how many of its workers activate GPU profiling
(`--gpu-max-workers`). `perf-agent-mcp`, a new MCP server, lets an AI agent
read profiles and run a capture, change, re-capture loop. In attached runs
`gpu-cuda-profile` drains on pressure, so far fewer executions are evicted at
high kernel rates. The kernel floor is unchanged:
Linux 6.2 and later (6.5 for `--gpu-max-workers`).

### Added

- `--follow-children` (library: `perfagent.WithFollowChildren()`) profiles
  `--pid` and every process descended from it, including processes started
  during the capture, such as gunicorn workers or torchrun training
  processes. It works with `--profile`, `--offcpu`, `--pmu` and `--gpu`, needs
  the host PID namespace, and reports at the end of the run which processes
  were followed and what was missed. Linux 6.2 or newer; validated on 6.6
  and 7.3.
- `cmd/flamegraph` reads profiles through a profile model: `-facts NODE` prints
  one node's path facts as JSON, `-list-nodes N` lists the widest nodes, and
  `-diff BASE` writes a comparison page and its JSON. `-execlog` and
  `-execlog-base` name the executions sidecars; none is ever found implicitly.
  The diff JSON format is unstable: it is a flat `nodes` list in pre-order,
  each node carrying an `id` and its `parent`'s `id`.
- `cmd/perf-agent-mcp`, an MCP server over stdio that lets an AI agent
  investigate profiles with `open`, `top`, `path`, `sandwich`,
  `gpu_kernels_for`, `facts`, `diff`, `source` and `render_flamegraph`. It is
  offline, holds no capabilities, checks every figure an agent states against
  the engine, and is built from source only. Without `--perf-agent` it is
  read-only. See [docs/mcp.md](docs/mcp.md).
- `perf-agent-mcp --perf-agent PATH` lets an agent capture profiles and run a
  capture, analyse, change, re-capture loop. `capture` profiles a process of
  the user's or a command it launches by running the user's setcap'd
  `perf-agent` for a bounded time, and answers a job id at once;
  `capture_wait` waits at most 45 s per call and returns each profile's
  handle and, with `compare_with`, the diff against the baseline with its
  comparability; `capture_cancel` and `capture_list` complete the set.
  Captures are grouped in series under `<profiles>/captures` (`--captures`),
  recorded in manifests so a restarted server finds them, and kept within a
  TTL (`--capture-ttl`, default 7 days) and a byte budget by retention, the
  one place the server deletes files, and only files it can prove it wrote.
  Failures are one JSON error with a code, whether to retry and when, and
  the next step. Launched commands run with `no_new_privs`, a scrubbed
  environment, no shell and, where the user's cgroup tree is delegated, a
  cgroup of their own; `--capture-command` limits which programs may run. A
  detached reaper cleans up each capture's processes when the server or its
  client goes away. Cleanup is bounded: without a delegated cgroup or a
  subreaper some descendants can survive, and survivors are reported (see
  [docs/mcp-reference.md](docs/mcp-reference.md#known-limits)). The server refuses to capture as root, with
  capabilities, or under `no_new_privs`. The new limits are
  `--limit Capture.*`. `--gpu-shim` enables GPU captures.
- The live page (`page_open`, `page_explain`, `page_diff`, `page_show`) is
  not exposed by the stdio `perf-agent-mcp`, which has no `--live` flag and
  opens no listener; it will ship with a separate serve binary. Limits
  `MaxPublications`, `MaxRetainedBytes` and `MaxPageClients` are kept for it.
- `--gpu-max-workers=N` or `=P%` (library: `perfagent.WithGPUMaxWorkers`,
  `WithGPUMaxWorkersPercent`) lets only some followed workers activate GPU
  profiling; the others stay dormant and cost nothing measurable. Workers
  opt in with `PERFAGENT_GPU_ACTIVATION=grant` and ask before they load
  CUPTI; without the variable nothing changes. The cap holds across an agent
  restart, and the follow report adds a `gpu_workers:` line and per-worker
  health. Needs `--follow-children --gpu` and Linux 6.5 or newer.

### Fixed

- `gpu-cuda-profile` in attached runs (`-pid`, `-discover` and collector
  mode) drains its timeline as soon as a ring passes half full, not only on
  the `-drain-every` ticker. Every mode, including launch mode, also keeps
  draining on pressure while it waits for the last records at shutdown.
  Before, more than about 33k kernel completions per second across the
  profiled processes evicted executions and their GPU time was missing from
  the profile. A producer that outruns collection can still cause evictions,
  and they are still reported. On an RTX 3090 with 16 processes at about
  4000 launches/s each, evicted executions went from 58,468 to 0; with 64,
  from 462,768 to 0 in 9 of 10 runs
  ([#288](https://github.com/dpsoft/perf-agent/pull/288)).
- In a fused flame graph (`cmd/flamegraph -fuse`), the tooltip of every CPU
  frame and of the `all` root said its width was GPU time launched from that
  call path. Each fused root now says what its own width measures
  ([#270](https://github.com/dpsoft/perf-agent/pull/270)).
- A GPU profile taken with `gpu_sample_period=1` (every launch carried its
  CPU stack) no longer shows the "one launch in N" sampling warning or
  tooltip clause, which was false there. Warnings about launches that really
  have no CPU stack remain
  ([#270](https://github.com/dpsoft/perf-agent/pull/270)).

### Internal

- A TLA+ model of the GPU worker grant protocol, checked by `make tla` and in
  CI ([#278](https://github.com/dpsoft/perf-agent/pull/278)).
- Tests that failed intermittently on shared CI runners now measure what they
  claim without depending on timing
  ([#284](https://github.com/dpsoft/perf-agent/pull/284),
  [#285](https://github.com/dpsoft/perf-agent/pull/285),
  [#287](https://github.com/dpsoft/perf-agent/pull/287)).

## [1.5.3] - 2026-11-15

A fix release that adds support for Linux 7.1 and later. The kernel floor is
unchanged: Linux 6.2 and later. On Linux 7.1 and later, whose BTF header was
extended, perf-agent 1.5.2 and earlier cannot load any BPF program; 1.5.3 can.
On kernels before 7.1 both versions work.

### Fixed

- On Linux 7.1 and later every BPF program failed to load with `apply CO-RE
  relocations: load kernel spec: load vmlinux: parsing .BTF header: header
  contains non-zero trailer`, so no profiler could start. The header in
  `/sys/kernel/btf/vmlinux` grew from 24 to 32 bytes to describe the new BTF
  layout section, and cilium/ebpf v0.21.0 refused a longer header whose extra
  bytes are not zero. perf-agent now uses cilium/ebpf v0.22.0, which reads it
  ([#266](https://github.com/dpsoft/perf-agent/pull/266)). Seen on Fedora 44
  with kernel 7.3.3; kernels before 7.1 are not affected.
- The "Interactive version" links in the README and in
  `docs/use-cases.md` opened the flame graph's HTML source on GitHub. They
  now open the rendered page through htmlpreview.github.io
  ([#267](https://github.com/dpsoft/perf-agent/pull/267)).

### Changed

- With cilium/ebpf v0.22.0 the kernel's BTF is no longer cached for the life
  of the process: each set of BPF programs parses it again when it loads. That
  adds a few tens of milliseconds per load at start-up, and less memory stays
  in use afterwards.
- cilium/ebpf v0.22.0 uses a BPF token when one is available. As root or with
  file capabilities on the host nothing changes. Inside a user namespace that
  delegates BPF through a token (LXC, Incus, systemd), the token's limits
  apply.

### Internal

- `github.com/cilium/ebpf` is v0.22.0 in both `go.mod` and `test/go.mod`, and
  the bpf2go wrappers are regenerated with it. No BPF object changed.

## [1.5.2] - 2026-11-12

A packaging and licensing release. Release archives and both container images
now carry the project license, the third-party notices and the full license
texts; a fresh checkout resolves its Go modules without a local blazesym path;
and the GPU stack memo no longer reuses a stack that resolved no frame. The
CUDA hang known issue is corrected: it is caused by host WiFi receive traffic,
not by perf-agent.

### Added

- Release binaries are also published as `.tar.gz` archives that carry
  `LICENSE`, `THIRD_PARTY_NOTICES.md` and the full third-party license texts.
  The bare binaries are still published under the same names.
- Both container images carry the license and third-party notices under
  `/usr/share/licenses/perf-agent/` and set `org.opencontainers.image.licenses`.

### Changed

- `go.mod` and `test/go.mod` require the blazesym Go binding at the commit of
  `.blazesym-ref` from the module proxy instead of replacing it with a path on
  a developer's machine. A fresh checkout now resolves its modules, CI and
  the agent image no longer rewrite `go.mod` before building, and a check
  fails when `go.mod` and `.blazesym-ref` name different commits. `make`
  finds blazesym next to the main checkout unless `LIBBLAZESYM_SRC` is set.
- The eBPF programs in `bpf/` are declared GPL-2.0-only in `bpf/LICENSE` and
  `bpf/LICENSING.md`, which matches the `GPL` license they already declared to
  the kernel. The rest of the project remains Apache-2.0.
- The shim image's `busybox:stable` base is pinned by digest, so the BusyBox
  version named in the notices is the one shipped.

### Fixed

- Code adapted from Grafana Pyroscope (`pprof/pprof.go`, `bpf/perf.bpf.c`) now
  carries attribution, and the vendored libbpf headers now ship with their
  license texts.

- The Known issues of 1.5.0 and 1.5.1 blamed `--profile` for a CUDA process
  stopping in `cuCtxSynchronize` or failing with Xid 13/31
  ([#240](https://github.com/dpsoft/perf-agent/issues/240)). It is triggered by
  WiFi receive traffic through a MediaTek MT7925 adapter on the host, with or
  without perf-agent, and both entries now say so.
- The GPU stack memo no longer remembers a launch stack that symbolization
  resolved no frame of. The symbolizer reports a failed batch as address-only
  frames with no error, so one transient failure could serve unnamed frames
  for that call path for up to 2 s. A partly resolved stack is still
  remembered.

### Internal

- blazesym is pinned to the release in `.blazesym-ref` (`capi-v0.1.11`, on
  blazesym 0.2.7) for CI, release binaries and container images, which used to
  build whatever its main branch held. `make build` warns when the local
  checkout is at another ref or was built without xz.

## [1.5.1] - 2026-11-10

A patch release for `--gpu` under a heavy launch rate. Batches that arrived out
of order were counted as lost, stopping a capture discarded what the probes had
already written, and most sampled launches lost their CPU stack while the
consumer was busy symbolizing. On an RTX 3090, a capture of exactly 4 million
launches now attaches a CPU stack to all 499,928 sampled launches instead of
about 14%, with the agent using about 170% CPU instead of about 200%.

### Added

- `--gpu-stack-memo N` sets how many symbolized GPU launch stacks are
  remembered for reuse (default 4096); `-1` turns the memo off.

### Fixed

- GPU `sequence_gaps` no longer counts batches that arrive out of order as
  lost, and no longer counts the same region twice after a late batch
  ([#241](https://github.com/dpsoft/perf-agent/issues/241)). A batch is a gap
  only when it never arrives within a bounded reorder window. The shutdown line
  also reports `reordered` and `stale`.
- Stopping a GPU capture now ends it at the stop
  ([#242](https://github.com/dpsoft/perf-agent/issues/242)). The probes are
  detached immediately, instead of at final cleanup after the profile is
  written. Records already in the ring are drained into the profile, instead
  of being discarded by closing the reader. The drain is bounded, and anything
  it leaves behind is reported as `stop_unread_bytes`. Drop counters read
  after the stop no longer include activity from after the capture. On an
  RTX 3090, a 5 s capture cut in the middle of a 4-million-launch loop kept
  1.69 to 1.85 million executions in three runs, against about 1.5 million
  before.
- Most sampled GPU launches arrived without a CPU stack under a heavy launch
  rate ([#244](https://github.com/dpsoft/perf-agent/issues/244)). The consumer
  spent most of its time symbolizing one stack per sampled launch, and
  `gpu_stacks` filled while entries waited to be freed. A launch whose call
  path was symbolized in the last 2 s now reuses that result. On an RTX 3090
  at about 280k sampled launches per 4 s, stacks attached went from 19% to
  100%, and the consumer's CPU dropped from 3.9 s to 1.7 s per 4 s window.
  `--gpu-stack-memo` sizes or disables it, and the shutdown log now says why
  stacks were missing.

### Known issues

- A CUDA process profiled with `--profile` can still occasionally stop in
  `cuCtxSynchronize` with the GPU idle, or fail with an NVRM Xid 13 or 31,
  around the moment the profiler attaches or detaches
  ([#240](https://github.com/dpsoft/perf-agent/issues/240)). This release does
  not change it.
  **Corrected after release:** perf-agent does not cause this. The same
  failure happens with no perf-agent and no perf event at all, while the host
  receives WiFi traffic through a MediaTek MT7925 adapter (`mt7925e`). On the
  affected host, CPU, NVMe and loopback network load did not trigger it. Avoid
  WiFi downloads during CUDA work on such hosts, or use a wired NIC; see #240.

## [1.5.0] - 2026-11-05

A GPU release. NVIDIA device telemetry joins the GPU profile: temperature,
power, memory, utilization and clocks, in the console, as JSONL, over OTLP, and
in the HTML report next to the flame graph. The GPU profile is now aggregated,
so the agent's memory follows distinct stacks and labels instead of the number
of kernels: on an RTX 3090 capturing about 3 million kernels in 15 s, peak RSS
went from about 7 GB to about 0.9 GB.
**If you count pprof samples as GPU executions, read the `GPU profile written`
line or `--gpu-executions-output` instead** (see Changed).

### Added

- Offline GPU telemetry in HTML profiles: a collapsible summary and a dedicated
  comparison tab, with per-field valid counts, missing-value reasons and explicit
  physical-device scope. The offline renderer accepts a matching JSONL sidecar.
  Profiles and telemetry share a capture identity and observed lifecycle window;
  continuous telemetry can keep running after the finite report is frozen.

- Continuous GPU telemetry with bounded JSONL rotation, per-window summaries,
  NVML rediscovery/recovery, and finite profiles that release resources while
  telemetry continues. Explicit `--otlp` exports timestamped sensor gauges over
  OTLP/HTTP with bounded buffering, timeouts and cooperative writer ownership.

- Optional finite GPU device telemetry through NVML: temperature, power, memory,
  utilization, clocks and clock-event reasons, with console summaries and JSONL
  readings. Runs alone without a PID or BPF, or alongside a profile. `/metrics`
  remains internal diagnostics; unsupported readings are explicit, not zeros.

- **`--gpu-executions-output` and `cmd/gpuexec`**: the per-execution detail of
  the aggregated GPU profile (aggregated sample, execution, correlation id,
  value), streamed to disk during the capture and bound to the profile it was
  written with ([#245](https://github.com/dpsoft/perf-agent/issues/245)).

### Changed

- **The GPU profile aggregates executions by stack and labels by default**
  ([#245](https://github.com/dpsoft/perf-agent/issues/245)). It used to hold one
  sample per kernel execution, so the agent's memory grew with the number of
  kernels: about 640 bytes each, 150 MB for a 243,387-kernel fine-tuning capture.
  Aggregated, the same capture holds about 3 MB, with identical totals and flame
  graphs. Samples no longer carry `gpu_correlation`; pass
  `--gpu-per-execution-samples` for the previous shape. Tools that counted pprof
  samples as executions must use the `GPU profile written` line or the
  executions log instead.

- The cap of 20,000 distinct `gpu_pc` values now holds for the whole GPU
  capture instead of restarting on every drain, so a long PC-sampled capture
  stays within it. It bounds that label's cardinality, not the profile's
  memory as a whole. Samples past it lose only `gpu_pc`, and `perf-agent` now logs
  how many did; it used to drop the count.

- GPU timeline snapshots reuse the drained rings instead of allocating new
  ones. In the benchmark that measured it, bytes allocated fell 59% in
  `Timeline.Snapshot` and about 30% overall
  ([#243](https://github.com/dpsoft/perf-agent/pull/243)).

- GPU sampled-launch messages reserve 96 bytes instead of a full 3,112-byte
  batch in the BPF transport, reducing buffer pressure without changing the
  record format or sampling policy.

- `make build` keeps system libraries dynamic for NVML loading and links the
  blazesym archive explicitly, without requiring its shared library at runtime.

### Fixed

- The HTML report of a finite GPU-telemetry capture could miss the final NVML
  sample that the JSONL output has. Both were produced at the capture deadline,
  and the report was often frozen first. The profile now stops after that sample
  is published, waiting at most 500 ms, so a stalled driver cannot hold it open.

- GPU telemetry in a profiled capture now starts with the profile's window,
  not after the agent has attached, which can take seconds for a Python
  process. The HTML report covered only the end of the window and flagged
  it: on a fine-tuning capture, the first NVML reading came 10 s after a
  16.5 s window opened.

- GPU shutdown diagnostics no longer add record loss, batch sequence gaps and
  missing CPU stacks into a misleading `LOST` total. BPF record drops are
  reported by kind; missing attribution and timeline evictions stay separate.

- `--pmu` no longer reports the time since boot as the first on-CPU interval
  of each CPU, which every run rejected with a histogram error and a short
  uptime would have accepted as a huge outlier
  ([#236](https://github.com/dpsoft/perf-agent/issues/236)).

### Known issues

- A CUDA process profiled with `--profile` can occasionally stop in
  `cuCtxSynchronize` with the GPU idle, or fail with `unspecified launch
  failure` and an NVRM Xid 13 or 31, around the moment the profiler attaches
  or detaches ([#240](https://github.com/dpsoft/perf-agent/issues/240)). On an
  RTX 3090 with Linux 6.19 and the NVIDIA 610 driver it happened about once
  in a hundred attach cycles. It predates this release and is being
  investigated.
  **Corrected after release:** perf-agent does not cause this. The same
  failure happens with no perf-agent and no perf event at all, while the host
  receives WiFi traffic through a MediaTek MT7925 adapter (`mt7925e`). On the
  affected host, CPU, NVMe and loopback network load did not trigger it. Avoid
  WiFi downloads during CUDA work on such hosts, or use a wired NIC; see #240.

### Internal

- CI lints without golangci-lint's analysis cache, which had let stale
  results pass ([#234](https://github.com/dpsoft/perf-agent/issues/234)).

## [1.4.1] - 2026-11-04

A patch release for `--gpu`, which could write a profile missing GPU work
without saying so. On a BF16 LoRA fine-tuning run on an RTX 3090, a 64-step
window kept 131,072 of 243,387 kernels with v1.4.0 and keeps all 243,387 now;
windows under 2 s, which v1.4.0 reported as "no GPU activity", are written
whole.

### Fixed

- **`--gpu` no longer drops GPU work past 65,536 executions per interval, and
  says so if it ever does** ([#228](https://github.com/dpsoft/perf-agent/issues/228)). The GPU profiler drained its timeline only
  every 2 s, and the timeline holds 65,536 executions, so a workload completing
  more than ~33k kernels/s lost the oldest with no message. On an RTX 3090,
  a 4 s capture of 120k–350k kernels/s produced exactly 65,536 samples; it now
  produces 400,426. The profiler also drains whenever the timeline passes half
  full, and anything still evicted gets its own `LOST` line.
- **A `--gpu` capture shorter than 2 s is no longer reported as empty.** The
  agent counted GPU samples before the final drain, so it logged "no GPU
  activity was observed" and wrote no profile.

## [1.4.0] - 2026-11-01

A fixes release for the GPU adapter and for symbolization. Three ways the CUDA
adapter could hang or crash the profiled process are gone, and debuginfod is now
opt-in: **if you relied on `DEBUGINFOD_URLS` alone, add `--debuginfod`.**

### Added

- **Python frames in system-wide captures** ([#194](https://github.com/dpsoft/perf-agent/issues/194)).
  An `-a` capture used to enrol no interpreter, so every Python process in it
  had native-only stacks. It now enrols each CPython process the first time it
  is sampled, on a background goroutine off the sample path. A process that is
  never sampled is never stopped, and one sampled before it execs into Python
  is looked at again after the exec. Its first samples, taken before
  enrolment, stay native-only. A shutdown line reports how many sampled
  processes were looked at and how many a module recognised.

- **`--debuginfod-prefetch`, for debuginfo too large to fetch during a
  capture** ([#224](https://github.com/dpsoft/perf-agent/issues/224)). It fills the symbol cache for `--pid` or `-a`
  with no time budget, then exits. A capture now stops a download about a
  second in if it cannot finish within `--symbol-fetch-timeout`. When the file
  could not fit even a whole budget, later captures skip it for 24 hours instead
  of paying the budget again. Before, Mesa's 233 MB `libgallium` debuginfo cost
  5 s on every capture and was never cached. The summary line gains
  `too_slow=`.

### Changed

- **`DEBUGINFOD_URLS` no longer turns on network symbolization by itself**
  ([#111](https://github.com/dpsoft/perf-agent/issues/111)). Pass `--debuginfod` to fetch from the servers it names,
  or `--debuginfod-url=URL` as before. Distributions set the variable for users
  who never asked a capture to wait on downloads (Fedora ships it), and the
  wait is real: 6–15 s system-wide captures spent 13–33 s symbolizing against
  `debuginfod.fedoraproject.org`. When the variable is set and ignored, a
  startup line says so. Library callers: `WithDebuginfodFromEnv()` is the
  equivalent option.

  **If you relied on the variable alone, add `--debuginfod`.**

### Fixed

- **The CUDA adapter could deadlock the application at module load**
  ([#211](https://github.com/dpsoft/perf-agent/issues/211)). Under lazy module loading, the adapter computed the cubin CRC on
  the application's thread, inside `cuLaunchKernel`, while its timer held the
  CUPTI guard across an activity flush. A PyTorch workload hung in 1 of 8
  runs with only the shim injected, and 4 of 7 captures with the agent came
  back empty. The application thread now only copies the cubin; the CRC and
  the `gpu_module_load_v1` record are computed on the adapter's timer. On an
  RTX 3090: 30 of 30 runs completed. The exit report gains
  `cubin_pending_full` and `cubin_pending_depth`.
- **PC sampling crashed PyTorch on hosts with a CUDA toolkit installed**
  ([#215](https://github.com/dpsoft/perf-agent/issues/215)). CUPTI loads `libnvperf_host.so` by name, so the CUDA 13 wheels'
  CUPTI picked up the toolkit's copy and segfaulted at context creation, 20 of
  20 runs. With a PC tier selected, the adapter now loads the copy next to the
  `libcupti` in use first. If a different copy is already mapped, PC sampling
  is turned off for that process and the log names both paths, instead of the
  process crashing. The exit report gains `nvperf=`.
- **Continuous PC sampling deadlocked processes that unload modules from
  several threads** ([#214](https://github.com/dpsoft/perf-agent/issues/214)), 15 of 15 runs. The adapter's timer held the
  CUPTI guard across `cuptiActivityFlushAll`, which waits on a CUPTI worker
  that needs the driver lock the unloading thread holds. The flush now runs
  outside the guard; the exit report's `cupti_flush_under_guard` must read 0.
  `make -C shim check-nvidia-unload` reproduces the case on a GPU.
- **Symbolization on distributions that ship MiniDebugInfo** ([#220](https://github.com/dpsoft/perf-agent/issues/220)).
  Fedora and RHEL strip binaries down to an xz-compressed symbol table in
  `.gnu_debugdata`. libblazesym_c was built without its `xz` feature, so every
  batch touching such a file (python3, libpython, libm on Fedora) failed with
  `unsupported` and its frames came out as module+offset. Every build site,
  the container image included, now builds it with `--features blazesym/xz`
  and `LZMA_API_STATIC=1`, which bundles liblzma into the static archive so the
  agent gains no runtime dependency. If you build libblazesym_c yourself, see
  BUILDING.md.
- **A `permission denied` batch failure now names its fix.** Processes owned
  by another user need `cap_dac_read_search` (or root) to open
  `/proc/<pid>/map_files`; the log line says so, and
  [requirements](docs/requirements.md) documents the capability as optional.
- **debuginfod: a distant server is no longer refused as unreachable, and
  failed fetches are visible** ([#111](https://github.com/dpsoft/perf-agent/issues/111)).
  - The connect bound added in 1.3.0 was 300 ms, which is less than one TCP
    SYN retransmit (1 s). It refused debuginfod.fedoraproject.org, which
    connected in 180–360 ms from the workstation measured. It is now 1.5 s, so a
    blackholed network still fails in 1.5 s rather than the 5 s fetch timeout.
  - The summary line always printed `fetches ok=0 404=0 err=0 bytes=0MB` for
    debuginfo, because the code path that fetches it never updated those
    counters. It now does, and each fetch that fails for a reason other than
    a 404 is logged once per build-id with the binary's path. A file too
    large for the budget is now stopped early instead (see
    `--debuginfod-prefetch` above).
- **`--no-debuginfod` did nothing** ([#111](https://github.com/dpsoft/perf-agent/issues/111)).
  It set an option that nothing read, so a capture with it still fetched from
  `DEBUGINFOD_URLS`. It now always wins, and combining it with `--debuginfod`
  or `--debuginfod-url` is an error.

### Internal

- CI runs the shim's ThreadSanitizer tests on amd64 and arm64 ([#213](https://github.com/dpsoft/perf-agent/issues/213)).

## [1.3.0] - 2026-10-15

The GPU and Python release. perf-agent can now attribute CUDA kernel time to the
CPU stacks that launched it, and name Python frames walked out of the live
interpreter — neither of which modifies the application being measured.

### Added

- **GPU profiling for CUDA workloads.** A CUPTI adapter is injected into the
  target by the CUDA driver through `CUDA_INJECTION64_PATH`, emits USDT probes,
  and an eBPF consumer joins each kernel execution to the CPU stack that
  launched it, keyed on CUPTI's correlation id. A profile reads as one tower:
  the application's own frames above `cudaLaunchKernel`, and the kernel
  beneath. Validated on an RTX 3090: 505/505 sampled launches carry a stack
  that reaches a real root, joins cannot cross a process, and no stack is lost
  to batch ordering ([#30](https://github.com/dpsoft/perf-agent/issues/30), [#34](https://github.com/dpsoft/perf-agent/issues/34), [#37](https://github.com/dpsoft/perf-agent/issues/37),
  [#38](https://github.com/dpsoft/perf-agent/issues/38), [#40](https://github.com/dpsoft/perf-agent/issues/40), [#43](https://github.com/dpsoft/perf-agent/issues/43)).

  Launches are sampled one in N. The agent does not set that: the **adapter**
  reads `PERFAGENT_GPU_SAMPLE_PERIOD` (default 8) from the *target's*
  environment, so it must be set alongside `CUDA_INJECTION64_PATH` before the
  workload starts. `cmd/gpu-cuda-profile` additionally exposes it as `-period`
  for runs it launches itself.

  Attachment uses the `uprobe_multi` BPF link rather than the `perf_uprobe`
  PMU, which is what lets it run without `CAP_SYS_ADMIN` — measured: the PMU
  path fails `EACCES` under `CAP_BPF`+`CAP_PERFMON`. That costs a Linux 6.6
  floor for the GPU path; below it the PMU path works and needs
  `CAP_SYS_ADMIN`.

- **Python frames, walked from BPF and named** ([#83](https://github.com/dpsoft/perf-agent/issues/83),
  [#130](https://github.com/dpsoft/perf-agent/issues/130), [#132](https://github.com/dpsoft/perf-agent/issues/132)). A capture walks the interpreter's own
  `_PyInterpreterFrame` chain and splices Python frames into the native stack
  at the `_PyEval_EvalFrameDefault` frame they were running in, so a
  Python → C extension → Python stack comes back interleaved rather than as C
  frames alone. Frames carry qualname and file:line — `pa_train_step
  (torch_workload.py:76)`, not an address. A frame whose code object cannot be
  resolved keeps the `python:0x…` form rather than guessing.

  Nothing is injected into the target and no new capability is required, though
  enrolling a process briefly ptrace-stops one thread to read the TLS base the
  interpreter's thread-state lookup needs (once, at attach; the sampling path
  reads it from the kernel). An interpreter that cannot be walked is refused by
  name on stderr, never walked with guessed offsets.

  Covers **CPython 3.12–3.14** GIL builds on **amd64 and arm64**, glibc only, including
  distro interpreters whose eval loop is split by LTO and reachable only
  through `.gnu_debugdata` ([#170](https://github.com/dpsoft/perf-agent/issues/170), [#190](https://github.com/dpsoft/perf-agent/issues/190)). Limits are
  listed under **Known limitations** below.

- **GPU PC sampling, two tiers.** `-gpu-pc-sampling=continuous` is measurably
  free (−0.03%, and −0.006%/+0.017% on two earlier independent runs).
  `serialized` reaches instruction-level attribution with stall reasons but
  perturbs the workload, so it requires an explicit
  `-gpu-pc-sampling-acknowledge-perturbation` and is duty-capped at 5% — the
  arm measured at +4.31% ([#103](https://github.com/dpsoft/perf-agent/issues/103), [#104](https://github.com/dpsoft/perf-agent/issues/104), [#107](https://github.com/dpsoft/perf-agent/issues/107)).

- **Collector deployment: one agent per node.** `-mode=collector` installs the
  shim it carries into a `hostPath` directory, attaches once with `PID: 0`, and
  profiles every process that maps that inode — including ones that start
  later. Measured on hardware rather than assumed: a workload started *after*
  the link existed, never discovered and with rediscovery disabled, contributed
  120,000 samples; a byte-identical copy at another path contributed none
  ([#147](https://github.com/dpsoft/perf-agent/issues/147), [#148](https://github.com/dpsoft/perf-agent/issues/148)).

  This is **not** zero-touch. The application pod still declares a volume mount
  and `CUDA_INJECTION64_PATH`; a `hostPath` shim changes which inode that names
  rather than removing the variable. Injecting those without editing the pod
  needs a mutating admission webhook, which is not built.

- **Attach to a running process.** `-pid` and `-discover` profile processes this
  command did not start, which is what a sidecar and a node collector both
  need. Late attach is reported rather than papered over: the adapter captures
  module bytes only while a consumer is present, so modules loaded before the
  attach carry no source line and every attached run says so
  ([#136](https://github.com/dpsoft/perf-agent/issues/136), [#138](https://github.com/dpsoft/perf-agent/issues/138)).

- **Published artifacts.** Release tags publish `ghcr.io/dpsoft/perf-agent` and
  `ghcr.io/dpsoft/perf-agent-shim` as multi-arch images, plus
  `gpu-cuda-profile-linux-{amd64,arm64}` binaries. Both images carry the same
  tag deliberately — the shim's USDT record layouts are frozen per version and
  the agent decodes them — though nothing at runtime refuses a mismatched pair
  ([#149](https://github.com/dpsoft/perf-agent/issues/149), [#151](https://github.com/dpsoft/perf-agent/issues/151), [#153](https://github.com/dpsoft/perf-agent/issues/153)).

- **The GPU shim builds on aarch64.** The agent itself has shipped `linux/arm64`
  since v1 — binaries, BPF objects and CI all cover both architectures, and
  that is unchanged. What was missing is the GPU *shim*, which had never
  compiled on aarch64: it bound its USDT probe arguments to `rdi`/`rsi`/`rdx`
  by name with no architecture guards, and its own test had been skipping with
  "not x86-64" the whole time. The probes now bind the first three
  integer-argument registers of the platform ABI, and `probe_args_test` proves
  the binding on a native arm64 runner by trapping its own probe and reading
  the registers back ([#152](https://github.com/dpsoft/perf-agent/issues/152)).

- **An injection self-check.** `CUDA_INJECTION64_PATH` fails open and silent, so
  a broken install is otherwise indistinguishable from a workload that launched
  no kernels. Every run now says whether injection happened ([#135](https://github.com/dpsoft/perf-agent/issues/135)).

- **`--gpu-ring-bytes`, and GPU record loss is no longer silent**
  ([#204](https://github.com/dpsoft/perf-agent/issues/204)). `gpuprobe.Stats` counted every kind of loss and nothing
  printed it; `gpuprofile.Profiler` exposed no `Stats()` at all, so the agent
  could not read the counters even in principle. A capture that lost most of
  its GPU work still reported only `GPU profile written (N samples)`, and N
  alone cannot tell a quiet GPU from a lossy capture.

  A run now prints what arrived and, when any loss counter is non-zero, a
  `gpu: LOST` line naming each one. The loss is real and scales with the event
  rate: measured on an RTX 3090, the same workload lost 5.5% of records at the
  default sampling period and 90% at period 1, nearly all of it the BPF event
  ringbuf overflowing. What overflows is the CUPTI kernel *activity* records,
  which carry the GPU time itself — so lowering the period to buy attribution
  shrank the profile rather than coarsening it. `--gpu-ring-bytes` sizes that
  buffer; the compiled-in 4 MB default is unchanged.

- **Several profiles drawn as one flame graph** (`flamegraph -fuse`), which is
  how a CPU profile and a GPU profile become a single tree ([#158](https://github.com/dpsoft/perf-agent/issues/158)).

- **Flame graph rework.** A right-click menu (pin, zoom, hide a binary, copy
  frame/path/module), a frame-details panel, dark theme, a favicon, and runs of
  unnamed vendor frames collapsed to one frame named for the library. Hiding
  moves no time: widths are absolute in the markup, so hiding changes only
  depth, and a note above the chart names what is hidden ([#133](https://github.com/dpsoft/perf-agent/issues/133),
  [#142](https://github.com/dpsoft/perf-agent/issues/142), [#144](https://github.com/dpsoft/perf-agent/issues/144), [#145](https://github.com/dpsoft/perf-agent/issues/145), [#203](https://github.com/dpsoft/perf-agent/issues/203)).

- **`-keep-instrumentation-frames`.** By default a capture collapses CUPTI's
  callback machinery — 7 frames per sampled stack — to one marker, and the
  elision happens before the profile is written. The flag keeps them, for
  profiling perf-agent itself ([#145](https://github.com/dpsoft/perf-agent/issues/145)).

- **Go PGO actually works.** `pprof` now populates `Function.start_line`, which
  is what `go build -pgo=` reads; without it the toolchain silently inlined
  nothing ([#171](https://github.com/dpsoft/perf-agent/issues/171), [#180](https://github.com/dpsoft/perf-agent/issues/180)).

- **Per-sample pprof labels**, folded into the dedup hash, so a label set
  cannot silently merge two distinct samples
  ([#28](https://github.com/dpsoft/perf-agent/issues/28)). The Kubernetes pod
  labels that ride on them are not new — they shipped before v1.2.1.

- **`--no-debuginfod`** to disable network symbolization explicitly
  ([#119](https://github.com/dpsoft/perf-agent/issues/119)).

### Changed

- **`CAP_CHECKPOINT_RESTORE` is required rather than degraded around.** Without
  it every user-space frame resolves to a bare hex address; the agent now says
  so and refuses instead of producing a profile that looks fine and names
  nothing ([#41](https://github.com/dpsoft/perf-agent/issues/41)).

- **Debuginfod stops dominating short captures.** The fetch timeout went 30s →
  5s, after a 5s capture spent 87s in debuginfod because every build-id the
  servers cannot serve cost a full timeout synchronously ([#110](https://github.com/dpsoft/perf-agent/issues/110)).
  The *dial* is now bounded separately at 300 ms, so an unreachable server
  fails fast instead of burning the fetch budget on a connection that will
  never open — an air-gapped capture went 5.004 s → 301 ms ([#199](https://github.com/dpsoft/perf-agent/issues/199)).

- **MiniDebugInfo symbols are cached** per (dev, ino, size, mtime), which
  [#190](https://github.com/dpsoft/perf-agent/issues/190) made worth doing: `EvalRangesForFile` went 21.3 ms → 716 µs
  ([#197](https://github.com/dpsoft/perf-agent/issues/197)).

- **Interpreter enrolment no longer sleeps through the ptrace stop.** A flat
  1 ms poll dominated the stop; a bounded spin took the median from 1.088 ms to
  25 µs, and CI measures 5–13 µs ([#198](https://github.com/dpsoft/perf-agent/issues/198)).

### Fixed

- **pprof samples were stored root-first**, so `go tool pprof` read every
  profile this agent ever wrote inside out ([#164](https://github.com/dpsoft/perf-agent/issues/164)), and GPU projected
  frames had the same inversion ([#172](https://github.com/dpsoft/perf-agent/issues/172)).

- **Two defects in the default DWARF unwinder**: stack order, and lost
  userspace frames ([#155](https://github.com/dpsoft/perf-agent/issues/155), [#156](https://github.com/dpsoft/perf-agent/issues/156), [#157](https://github.com/dpsoft/perf-agent/issues/157)).

- **arm64 unwinding of large frames.** `CFAOffset` was `int16`, and AAPCS64
  keeps the CFA SP-rooted as the frame grows, so a 72,032-byte frame wrapped to
  6,496 and every arm64 walk ended three frames deep. x86-64 was immune because
  gcc pins the offset at 16 via `DW_CFA_def_cfa_register %rbp`
  ([#185](https://github.com/dpsoft/perf-agent/issues/185)).

- **A zero return address ends the walk and says so**, instead of being pushed
  as a `0x0` frame ([#187](https://github.com/dpsoft/perf-agent/issues/187), [#195](https://github.com/dpsoft/perf-agent/issues/195)).

- **A correlation-less PC sample kept its producing pid**, which three join
  counters needed to be reachable at all ([#184](https://github.com/dpsoft/perf-agent/issues/184), [#196](https://github.com/dpsoft/perf-agent/issues/196)).

- **A store-less `ehmaps` tracker crashed** instead of reporting, when a
  synthetic pid happened to exist ([#192](https://github.com/dpsoft/perf-agent/issues/192)).

- **`perf.data` now writes the `sample_id` trailer its attr promises**
  ([#161](https://github.com/dpsoft/perf-agent/issues/161), [#162](https://github.com/dpsoft/perf-agent/issues/162)).

- **The shared symbolizer is serialized** — concurrent use aborted the process
  from inside Rust ([#173](https://github.com/dpsoft/perf-agent/issues/173)).

- **Symbolization recovers names when blazesym fails a whole batch**
  ([#125](https://github.com/dpsoft/perf-agent/issues/125), [#127](https://github.com/dpsoft/perf-agent/issues/127)), and NVIDIA's stripped libraries get their
  symbols fetched ([#128](https://github.com/dpsoft/perf-agent/issues/128)).

### Removed

- **The Python perf-trampoline injector (`--inject-python`) and the `inject/`
  tree behind it.** It ptraced into a running CPython 3.12+ target and
  remote-called `sys.activate_stack_trampoline('perf')`. It mutated the process
  it measured, left trampoline overhead behind, required `CAP_SYS_PTRACE`, and
  could not profile an already-running process without injecting into it. Its
  replacement — walking the interpreter's frame chain from BPF — is in this
  release under **Added**.

  Unaffected: if the interpreter is started with `python -X perf` (3.12+) by
  whoever launches it, CPython writes `/tmp/perf-<pid>.map` itself and
  perf-agent still reads and decodes those `py::` entries as before.

- **Design documents and SDD reports left the tree** ([#201](https://github.com/dpsoft/perf-agent/issues/201)).

### Known limitations

- **Python enrolment is per-PID.** A `--pid` capture walks the interpreter; a
  system-wide `-a` capture does **not** enrol at all, so every Python process
  in it gets native-only stacks. The agent logs this rather than leaving it to
  be discovered from the profile. Enrolment was measured at ~6 ms per
  interpreter (~627 ms for 100), so the cost is affordable; what is undecided
  is the trigger ([#194](https://github.com/dpsoft/perf-agent/issues/194)).

- **Python frames are glibc only, on amd64 and arm64**
  ([#206](https://github.com/dpsoft/perf-agent/issues/206)). Both
  architectures have measured pthread-TSD offsets, and on both the attach
  path is checked against a live interpreter in CI: the TSD lookup is
  required to return the same `PyThreadState` the interpreter itself
  reports. A musl target is refused by name, as is a free-threaded
  (`Py_GIL_DISABLED`) build, and so is any architecture with no measured
  row — the walk declines rather than guessing an offset, because a wrong
  one returns a plausible wrong thread state rather than an error.

  The offsets are measured per architecture but not gated on a libc
  version (amd64 on Fedora glibc 2.43, arm64 on Ubuntu 24.04's). A probe
  re-measures them on whichever runner CI is on and fails on disagreement,
  which is what would catch a layout that moved.

  **Not covered on arm64:** CI validates the attach path there, not the BPF
  walker emitting Python frames into a profile. The walker object is built
  for aarch64 and shares the offsets, but no test on an arm64 runner
  observes frames coming out of it, so that half is reasoned rather than
  measured.

- **Off-CPU stacks stay native.** The off-CPU profiler exposes no Python maps,
  so `--offcpu` carries no Python frames.

- **Python + GPU is not validated on hardware by CI.** `gpuprobe` enrols
  interpreters the same way and inherits the same walker, and it has been run
  by hand on an RTX 3090, but no CI machine has a GPU.

- **The CUPTI integration is untested on ARM**, for want of an arm64 GPU node.
  That part is arch-independent C++ calling CUPTI APIs rather than anything
  register-level, but it has not been run.

- **`DEBUGINFOD_URLS` still enables network symbolization implicitly** on
  distributions that set it (Fedora does). `--no-debuginfod` turns it off; what
  the default should be is undecided ([#111](https://github.com/dpsoft/perf-agent/issues/111)).

## [1.2.1] - 2026-08-13

### Fixed

- Kernel-stack symbolization (`--kernel-stacks`) now works under kernel `lockdown=integrity` (Secure Boot). The v1.2.0 symbolizer relied on blazesym probing `/proc/kcore`, which is `CAP_SYS_RAWIO`-gated and absent from the standard `cap_perfmon`/`cap_bpf` set, so every batch returned `BLAZE_ERR_PERMISSION_DENIED` and kernel frames vanished from the pprof. Resolved by bumping blazesym to v0.2.4, which no longer reads `/proc/kcore` for the KASLR offset unless a vmlinux DWARF resolver is present ([#25](https://github.com/dpsoft/perf-agent/pull/25), [#26](https://github.com/dpsoft/perf-agent/pull/26)).
- On symbolization failure, kernel frames are now preserved as raw addresses (`Name: "0x<hex>"`, `Module: "[kernel.kallsyms]"`) instead of being dropped, so kernel context survives into the pprof and hot frames stay decodable via `/proc/kallsyms` ([#25](https://github.com/dpsoft/perf-agent/pull/25)).
- `--perf-data-output` now emits a `PERF_RECORD_MMAP2` per executable mapping of the target PID, so `perf script` / `perf report` resolve user-space frames instead of showing `[unknown]`. System-wide (`-a`) userspace mmaps remain a documented follow-up ([#25](https://github.com/dpsoft/perf-agent/pull/25)).

### Changed

- Bumped blazesym to v0.2.4 and removed the pure-Go `/proc/kallsyms` fallback introduced during hardening — the newer blazesym resolves lockdown-class hosts directly, so the fallback (and its `PERFAGENT_FORCE_KERNEL_FALLBACK` escape hatch and `KernelFallbackEngaged` counter) is no longer needed. `KernelLockdownEPERM` / `KernelOtherErr` / `KernelRawAddrFrames` counters remain for observability ([#26](https://github.com/dpsoft/perf-agent/pull/26)).

## [1.2.0] - 2026-05-15

### Added

- Opt-in kernel-mode stack capture and symbolization (`--kernel-stacks`). Interleaves kernel and user frames in the same pprof stack; off by default ([#21](https://github.com/dpsoft/perf-agent/pull/21)).

### Fixed

- Off-box symbolization for stripped binaries that lack `.gnu_debuglink` (the common Rust/Go release-build case). The v1.1.0 dispatcher relied on blazesym's split-debug lookup, which silently no-op'd without a debug-link. v1.2.0 adds a per-mapping classifier that normalizes addresses to file-VAs and symbolizes against the fetched `.debug` directly via blazesym's elf-virt API ([#22](https://github.com/dpsoft/perf-agent/pull/22)).

## [1.1.0] - 2026-05-08

### Added

- DWARF-based stack unwinding (`--unwind dwarf`) for binaries built without frame pointers ([#7](https://github.com/dpsoft/perf-agent/pull/7)).
- `--unwind auto` (default) with lazy CFI compilation — per-binary CFI is deferred until the first BPF miss notification, dramatically reducing startup cost on large fleets ([#11](https://github.com/dpsoft/perf-agent/pull/11)).
- Python perf-trampoline injector (`--inject-python`) — activates `sys.activate_stack_trampoline('perf')` on running CPython 3.12+ targets via `ptrace`, producing native + Python interleaved stacks ([#12](https://github.com/dpsoft/perf-agent/pull/12)).
- Namespace-aware `--pid` translation — target-namespace PIDs are translated to host PIDs for sidecar / `shareProcessNamespace` deployments. pprof samples carry k8s identity labels (`pod_uid`, `container_id`, `cgroup_path`, plus best-effort `pod_name` / `namespace` / `container_name`) parsed from the cgroup, with no kubelet API calls ([#14](https://github.com/dpsoft/perf-agent/pull/14)).
- Kernel-format `perf.data` emitter (`--perf-data-output`) — output is consumable by `perf script`, `perf report`, FlameGraph, hotspot, AutoFDO `create_llvm_prof`, etc. Requires `--profile` ([#17](https://github.com/dpsoft/perf-agent/pull/17)).
- Debuginfod-backed off-box symbolization (`--debuginfod-url`) — fetches DWARF on demand from `debuginfod`-protocol servers, keyed by GNU build-id, with a SQLite-indexed local cache and LRU eviction. Uses blazesym's `process_dispatch` hook for per-mapping routing ([#19](https://github.com/dpsoft/perf-agent/pull/19)).
- Benchmark infrastructure: scenario harness, fleet driver, and before/after report tool under `bench/` ([#9](https://github.com/dpsoft/perf-agent/pull/9)).
- Community files: LICENSE, CONTRIBUTING, CODE_OF_CONDUCT, SECURITY ([#15](https://github.com/dpsoft/perf-agent/pull/15)).

### Changed

- pprof frame model refactor for cleaner inline expansion ([#8](https://github.com/dpsoft/perf-agent/pull/8)).
- `internal/perfevent` extracted as a reusable per-CPU `perf_event_open` + `AttachRawLink` helper ([#13](https://github.com/dpsoft/perf-agent/pull/13)).
- README rewrite + intro / use-case / architecture trim ([#15](https://github.com/dpsoft/perf-agent/pull/15), [#16](https://github.com/dpsoft/perf-agent/pull/16)).

### Fixed

- PGO examples: `create_llvm_prof` + rustc invocations so the cycle works end-to-end ([#18](https://github.com/dpsoft/perf-agent/pull/18)).

[Unreleased]: https://github.com/dpsoft/perf-agent/compare/v1.7.0...HEAD
[1.7.0]: https://github.com/dpsoft/perf-agent/compare/v1.6.0...v1.7.0
[1.6.0]: https://github.com/dpsoft/perf-agent/compare/v1.5.3...v1.6.0
[1.5.3]: https://github.com/dpsoft/perf-agent/compare/v1.5.2...v1.5.3
[1.5.2]: https://github.com/dpsoft/perf-agent/compare/v1.5.1...v1.5.2
[1.5.1]: https://github.com/dpsoft/perf-agent/compare/v1.5.0...v1.5.1
[1.5.0]: https://github.com/dpsoft/perf-agent/compare/v1.4.1...v1.5.0
[1.4.1]: https://github.com/dpsoft/perf-agent/compare/v1.4.0...v1.4.1
[1.4.0]: https://github.com/dpsoft/perf-agent/compare/v1.3.0...v1.4.0
[1.3.0]: https://github.com/dpsoft/perf-agent/compare/v1.2.1...v1.3.0
[1.2.1]: https://github.com/dpsoft/perf-agent/compare/v1.2.0...v1.2.1
[1.2.0]: https://github.com/dpsoft/perf-agent/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/dpsoft/perf-agent/compare/v1.0.5...v1.1.0
[1.0.5]: https://github.com/dpsoft/perf-agent/releases/tag/v1.0.5
