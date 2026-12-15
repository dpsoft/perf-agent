<!-- docs/gpu-injection.md -->
# Installing the GPU adapter with CUDA injection

perf-agent profiles GPU work by getting a small shared library -- the *shim* --
loaded into the application's own process, where it subscribes to CUPTI and
emits USDT probes the agent consumes. The application is not rebuilt, not
relinked, and not otherwise modified.

This document is how to deliver that library, and how to tell whether it
actually arrived.

## The mechanism

The CUDA driver loads whatever `CUDA_INJECTION64_PATH` names, during `cuInit`,
and calls its `InitializeInjection`:

```
CUDA_INJECTION64_PATH=/path/to/libperfagent-gpu-nvidia.so ./your-cuda-app
```

Two properties of this mechanism drive everything below.

**It fails open and silent.** If the driver cannot load the library -- wrong
path, wrong architecture, a glibc the process does not have -- it carries on
exactly as though the variable were never set. Nothing is logged by the driver,
the application runs normally, and the profile comes out empty. *"The shim is
broken"* and *"this workload launched no kernels"* produce identical output.
Verifying injection is therefore not optional; see **Did it work?** below.

**`CUDA_INJECTION64_PATH` is absent from NVIDIA's public CUPTI documentation**
(only `NVTX_INJECTION64_PATH` is). It is the mechanism NVIDIA's own tools use
and that other profilers depend on, but treat it as semi-official surface.

## Which shim to use

Build the **portable** one for anything that leaves your machine:

```bash
make -C shim nvidia-portable      # needs podman/docker and CUPTI headers
```

`make -C shim nvidia` is for local work on the machine that built it. The
difference is not cosmetic: the shim is loaded into *someone else's* process, so
its requirements are requirements on the **target**.

| | `nvidia` (local) | `nvidia-portable` |
|---|---|---|
| glibc floor | your build machine's | **2.34** |
| libstdc++ | dynamic | statically linked in |
| RUNPATH | your CUDA path | none |
| loads on ubuntu 22.04 / 24.04 / 25.04 | not necessarily | **yes, asserted in CI** |

Both resolve CUPTI at **runtime**, so neither is tied to a CUDA major version
and neither needs the toolkit present in order to build.

`shim/elfgate.sh` checks a shim against those requirements and names any it
fails:

```bash
./shim/elfgate.sh shim/libperfagent-gpu-nvidia.portable.so 2.34
```

CI runs it on every change and additionally `dlopen`s the artifact inside
Ubuntu 22.04, 24.04 and 25.04 -- because the ELF version headers said an
unloadable shim was fine, and only `dlopen` disagreed.

## CUPTI is yours to supply

CUPTI ships with the **CUDA toolkit**, not the driver, and
`nvidia-container-toolkit` never injects it. The shim `dlopen`s
`libcupti.so.13`, `.12`, `.11`, then the bare soname; if none is present it says
so and lets the process run unprofiled rather than taking it down.

In a PyTorch image the pip-installed CUPTI is usually already present, under
`site-packages/nvidia/*/lib`. Put that directory on `LD_LIBRARY_PATH` if the
loader does not find it.

PC sampling also needs `libnvperf_host.so` from the **same** CUDA release as
CUPTI. CUPTI loads it by name, so with a pip-installed CUPTI on a host that
also has a CUDA toolkit, the loader would find the toolkit's copy, and the
mismatched pair crashes the process. With PC sampling on, the shim therefore
loads the `libnvperf_host.so` that sits next to the `libcupti` it resolved
before CUPTI looks for one. If a different copy is already loaded, the shim
turns PC sampling off for that process and logs both paths. The exit report
shows the outcome as `nvperf=pinned`, `matched`, `mismatched` or
`no-sibling` (`pin-failed` and `no-cupti-path` also exist, for the rare cases
where the shim cannot check).

## Delivering it

### Bare metal

```bash
CUDA_INJECTION64_PATH=/opt/perf-agent/libperfagent-gpu-nvidia.so ./your-app
```

### A container

The library must be inside the container and readable by the process. The
published image carries it, so there is nothing to build:

```bash
# Take the shim out of the image that ships it. The image is a carrier, not
# a program -- running it prints that and exits non-zero.
id=$(podman create ghcr.io/dpsoft/perf-agent-shim:v1.7.0)
podman cp "$id":/usr/local/lib/libperfagent-gpu-nvidia.so ./shim.so
podman rm "$id"

podman run --rm \
  -v "$PWD/shim.so":/opt/pa/shim.so:ro \
  -e CUDA_INJECTION64_PATH=/opt/pa/shim.so \
  your-cuda-image
```

Pin the version rather than using `:latest`. The shim's USDT record layouts
are frozen per release and the agent decodes them, so the two are meant to
match; nothing at runtime refuses a mismatched pair.

### Kubernetes

An init container copies the shim onto a shared volume, the application
container mounts it and sets the environment variable. See
[`examples/kubernetes/`](../examples/kubernetes/) for a full manifest and for
what does and does not work today.

**The agent must open the same inode**, not a copy of the same bytes: uprobe
attachment keys on `(dev, ino)`. Two copies of an identical file produce zero
probe fires and no error message.

## Did it work?

The single most useful check, because the failure is silent:

```bash
grep libperfagent /proc/<pid>/maps
```

Several file-backed mappings, `r-xp` among them, all sharing one inode. **No
output means injection did not happen** -- do not read the resulting empty
profile as "this workload used no GPU".

`cmd/gpu-cuda-profile` performs this check itself, and when a run samples no
launches it says which of the two causes it was: the shim mapped but the adapter
reported nothing, or the shim never mapped at all. It says nothing on a healthy
run.

The shim also reports its own state on stderr:

```
perfagent-cupti: initialized pid=26 sample_period=8 ... enroll=confirmed
```

and when it cannot find CUPTI:

```
perfagent-cupti: cannot load libcupti (tried libcupti.so.13, .12, .11, libcupti.so): ...
perfagent-cupti: CUPTI ships with the CUDA toolkit, not the driver ...
perfagent-cupti: not attaching; the process runs unprofiled
```

## Capabilities

The agent -- not the shim -- needs `CAP_BPF`, `CAP_PERFMON`, `CAP_SYS_PTRACE`,
`CAP_CHECKPOINT_RESTORE`, and `CAP_SYSLOG` for kernel stacks. It does **not**
need `CAP_SYS_ADMIN`, and that is a deliberate constraint rather than an
accident: the USDT consumer attaches through the `uprobe_multi` BPF link,
because the `perf_uprobe` PMU path requires `CAP_SYS_ADMIN` and that is what
gets a per-pod agent rejected by admission policy. It costs a **Linux 6.6**
floor.

## Profiling a process that is already running

A sidecar or a node collector cannot launch what it profiles: the kubelet
started it. `-pid` attaches to a process that is already running.

```
gpu-cuda-profile -pid 12345 -duration 60s -out gpu.pb.gz
```

The target must have been started with `CUDA_INJECTION64_PATH` already in its
environment — the driver loads the shim during `cuInit` and never again, and
nothing (not `-pid`, not `ptrace`) can add it to a live process afterwards.
That is why the init container sets the variable on the *application* pod
rather than on the profiler. If the shim is not in the target's mappings the
command refuses at startup and says so, rather than collecting nothing for a
full `-duration`.

Three things behave differently from a launched run, and all three are
consequences of not being the parent:

- **Flags that configure the target are refused, not ignored.** `-period` and
  `-gpu-pc-sampling` are read by the adapter out of the target's environment at
  `cuInit`. Accepting them here would change nothing while making the profile
  look as though it had been taken at a rate it was not.
- **The run ends when the target exits.** A sampled launch's stack is
  symbolized against `/proc/<pid>/maps`, which the kernel destroys the instant
  the process leaves; anything collected past that point has stacks that can
  never be resolved.
- **The timeline is drained on an interval** (`-drain-every`, default 2s)
  rather than once at the end. Its rings hold one interval, not a whole run —
  a 20 s attach to a process issuing ~5,500 launches/s overruns a run-length
  ring and loses GPU time outright.

Capabilities are the same set as a launched run; no `privileged`, no
`CAP_SYS_ADMIN`. A node collector additionally needs `hostPID: true` to see
the pids it is attaching to, which is a genuine privilege increase over the
sidecar and should be stated in a pod spec rather than absorbed quietly.

### One sample per stack, or per execution

By default `gpu-cuda-profile` merges executions with the same stack and labels
into one sample, so its memory grows with the distinct stacks, not with the
kernels run. With 64 processes launching about 256,000 kernels a second, one
sample per execution was more than half of its heap. Totals and flame graphs
are the same either way.

`-per-execution-samples` writes one sample per execution instead, each
labelled `gpu_correlation`, for workflows that narrow a profile to a single
kernel execution (`pprof -tagfocus gpu_correlation=cupti:<id>`). That is how
every run wrote its profile before this default changed. The final log line
gives both counts: the samples written and the projected rows, one per
execution or per PC sample.

## Multi-worker applications

A training or serving job usually runs one process per GPU worker, started by
a launcher (`torchrun`, a DataLoader pool, a serving supervisor). Each worker
inherits `CUDA_INJECTION64_PATH`, so each loads its own instance of the shim.
`--follow-children` profiles the launcher and every descendant it starts with
one profiler: the uprobes are attached once per shim file for every process,
and the BPF program keeps only batches from processes in the followed set.
Batches from other processes that map the same shim file are refused before
any of their data is read, and counted (`NotFollowed`).

What that costs, per worker:

- **Memory for module capture.** A worker retains the cubins it loads until
  the consumer takes them: a queue of up to 512 modules or 64 MiB, plus a
  pending list with the same bounds for modules loaded within one settle
  tick. In the worst case a worker briefly holds both, about 128 MiB.
- **Every worker pays the attached path.** The shim's per-launch work (the
  kernel-name hash, the intern table and the batch mutexes) is skipped only
  while no consumer is attached, and the probe semaphore is per shim file,
  not per process. While the profiler is attached, every process that maps
  the same shim file takes that path, followed or not; the refusal happens
  in the kernel, after the shim has done its work. The same holds for the
  fast exit in the kernel-activity path and for module capture, which starts
  once the consumer has enrolled or the semaphore is armed.
- **One CFI registration per worker.** Each followed worker that maps the shim
  gets its own unwind tables, built off the drain path and installed under
  its owner. An exec replaces them; an exit releases them.
- **An ownership check per batch.** Every batch's process is checked against
  the kernel's current generation for that PID before its registration is
  trusted, so a recycled PID never reuses an earlier process's tables.

Run workers that you do not want profiled from a separate copy of the shim
file: a different inode is a different uprobe target, and those workers then
take the unattached fast path.

## Activating GPU profiling in only some workers

Every worker that inherits `CUDA_INJECTION64_PATH` initialises its own CUPTI,
and an active worker costs memory in the worker, on the GPU and in the agent.
With many workers that total grows with the worker count. `--gpu-max-workers`
lets only some workers activate GPU profiling; the rest stay dormant and cost
nothing measurable. CPU, off-CPU and PMU profiling of every followed process
are unchanged.

```bash
# The application's environment: workers ask before they load CUPTI.
export CUDA_INJECTION64_PATH=/opt/perf-agent/libperfagent-gpu-nvidia.so
export PERFAGENT_GPU_ACTIVATION=grant

# At most 4 workers active:
perf-agent --gpu --gpu-shim "$CUDA_INJECTION64_PATH" --pid "$ROOT" --follow-children --gpu-max-workers=4
# Or 10% of the workers that asked, at least 1 and at most 8:
perf-agent --gpu --gpu-shim "$CUDA_INJECTION64_PATH" --pid "$ROOT" --follow-children \
  --gpu-max-workers=10% --gpu-max-workers-min=1 --gpu-max-workers-max=8
```

### How it works

- **Workers must run in grant mode.** With `PERFAGENT_GPU_ACTIVATION=grant` a
  worker asks the agent for permission inside `cuInit`, before it loads CUPTI,
  and loads it only if the answer is yes. Any other outcome — no answer, no
  agent, a refusal, a timeout — leaves it dormant for its whole life. The
  default, `always`, is today's behaviour, and a quota cannot hold such
  workers: the agent serves them as before and reports them as
  `noncompliant`. An unrecognised value of the variable means `grant`.
- **The wait is bounded.** The question and the existing startup rendezvous
  share one budget, `PERFAGENT_GPU_ENROLL_TIMEOUT_MS` (default 2000 ms), split
  between them rather than added. Setting it to 0 in grant mode makes every
  worker dormant.
- **First come, first served.** Grants go to the first workers that ask, in
  `cuInit` order. A percentage is of the workers that asked: with no exits,
  10% of 64 grants the 1st, 11th, 21st, … asker, 7 in all.
- **Dormant is for life.** A dormant worker never becomes active, and an
  active one stays active until it exits. Grants move only when the
  application recycles its workers (gunicorn's `max_requests`, for example).
  A worker that started while no agent was running is dormant for life too.
- **Only death frees a slot.** A worker's slot is released when the kernel
  reports its whole process gone, never on a guess.
- **Same network namespace.** The worker finds the agent through an abstract
  Unix socket, and those are per network namespace. The agent and the
  application must share it (host networking, or the same pod): an agent in
  another network namespace is never found, and every grant-mode worker
  stays dormant (`grant=no-listener` in its log). The same rule already
  applies to the startup rendezvous.
- **Bursts are bounded.** The agent answers grant requests at up to 256 at
  once and 64 per second afterwards, per user; requests beyond that get no
  (`denied_throttled` in the report), and those workers stay dormant.
- **One agent per shim.** The agent refuses to start if it cannot own both
  the grant endpoint and the enroll endpoint for the shim: "another collector
  owns the GPU grant or enroll endpoint for this shim". It needs Linux 6.5 or
  newer (`SO_PEERPIDFD`), and refuses to start, naming the reason, below it.

### After a restart

A new agent does not know which workers the previous one granted, and a
worker can be between its yes and loading CUPTI. So before it answers anyone,
the agent counts every running worker that maps the shim as possibly active
(`unknown`) — dormant workers included, because it cannot tell them apart —
and grants new workers only while that count stays under the limit.

- With `--gpu-max-workers=4` and only 2 workers still running from before,
  2 new workers can be granted.
- With 64 workers running (4 active, 60 dormant) and the same limit, all 64
  count. No new worker is granted until about 61 of them have exited; with an
  application that recycles its workers, grants resume as the old generation
  is replaced.
- An unknown worker that asks again may be granted without taking a second
  slot.

If the ledger (`--gpu-max-workers-ledger`, default 4096 records) cannot hold
every running worker, the agent refuses to start rather than undercount. The
GPU stacks of workers that were active before a restart use frame pointers
until they enrol again or produce valid GPU data.

### The report

At the end of the run the follow report adds one line:

```
follow: gpu_workers: mode=count 4 target=4 live=64 charged=4 granted=4 unknown=0 adopted=0 rolled_back=0 denied=60 denied_throttled=0 denied_ledger_full=0 unknown_granted=0 unknown_denied=0 released_dead=0 unwatched_charged=0 noncompliant=0 overshoot=0 exhausted=true unhealthy=0 not_confirmed=0
```

`target`, `live`, `charged`, `overshoot` and `exhausted` describe the workers
alive at the end; the other counts cover the whole run. A second line says
what the grant endpoint saw:

```
follow: gpu_grant: requests=64 dropped=0 malformed=0 accept_retries=0 denied_unbound=0 watch_errors=0 last_error=""
```

`dropped` counts requests answered with nothing because they could not be
tied to a followed process — a `--pid` that is not the workers' ancestor,
or, for an agent that is not root, workers of another user — and
`last_error` says why. Then one line per
active worker that is not confirmed healthy, or that reported a CUPTI enable
failure, at most 64:

```
follow: gpu_worker: pid=812345 start_ns=9182736450 state=granted health=unhealthy enable_failed=1 enabled=0 execs=0 zero_time=0 last_valid_age=n/a
```

A worker is `confirmed` once a valid kernel execution is attributed to it,
`unhealthy` if it launched kernels or reported an enable failure and no valid
execution followed within 30 s, and `not_confirmed` otherwise. Health never
frees a slot.

### What it costs, and the limits of these numbers

Measured on one RTX 3090 (driver 620.70.06, CUDA/CUPTI 13.3.1, Linux 7.3.3)
with 64 workers forked before `cuInit`, each launching kernels for about
15 s. Activation was forced per worker in that measurement, not granted by the
protocol above, so it measures the costs, not the protocol.

| active workers | worker memory (USS total) | GPU memory | agent peak RSS |
|---|---|---|---|
| none (no shim) | 5604 MiB | 16512 MiB | – |
| 0 | 5590 MiB | 16512 MiB | 98 MiB |
| 4 | 5684 MiB | 16560 MiB | 358 MiB |
| 16 | 5982 MiB | 16704 MiB | 767 MiB |
| 64 | 6914 MiB | 17280 MiB | 827 MiB |

- A dormant worker cost the same as one with no shim: 87.4 MiB against
  87.6 MiB of host memory, and the same 258 MiB of GPU memory.
- An active worker cost about 23 MiB more host memory and 12 MiB more GPU
  memory than a dormant one, with the default 4 MiB activity buffers.
- Throughput per worker was about the same active and dormant, in one 15 s
  sample of this workload; no latency distribution was measured.
- In that workload the collector stopped capturing more GPU time from about
  16 active workers on, and evicted executions beyond that; a quota does not
  fix that collector limit. The numbers vary with the GPU, the buffers and the
  CUDA version.

## What this does not yet cover

- **Retention costs the target memory.** The shim captures every module's
  bytes whether or not a consumer has attached, because the driver offers them
  exactly once and there is no way to ask again — so a process that is never
  profiled can hold up to 512 modules or 64 MiB (the consumer's own module
  store bounds) on a profiler's behalf. Past those bounds captures are dropped
  and counted; nothing grows without limit. `module_retained_unattached` in the
  adapter's exit report is what it is currently holding.
- **The collector still needs the application pod to opt in.** `-mode=collector`
  installs the carried shim into a `hostPath` directory and attaches to every
  process that maps that inode, including ones that start later — but the
  application pod still declares the volume mount and `CUDA_INJECTION64_PATH`.
  A `hostPath` shim changes which inode that variable names; it does not
  remove the variable. Injecting it without editing the pod needs a mutating
  admission webhook, which is not built.
