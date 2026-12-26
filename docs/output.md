# Output

## Output file naming

Output files are auto-named by process name + timestamp + profile type:

| Mode | Per-PID example | System-wide example |
|------|----------------|---------------------|
| `--profile` | `myapp-202604021430-on-cpu.pb.gz` | `202604021430-on-cpu.pb.gz` |
| `--offcpu` | `myapp-202604021430-off-cpu.pb.gz` | `202604021430-off-cpu.pb.gz` |
| `--pmu-output auto` | `myapp-202604021430-pmu.txt` | `202604021430-pmu.txt` |
| `--flamegraph-output auto` | `myapp-202604021430-on-cpu.html` | `202604021430-on-cpu.html` |

Process name comes from `/proc/<pid>/comm`. Override with `--profile-output` / `--offcpu-output`.

## PMU hardware counters

`--pmu` opens one perf group per CPU: cycles leads, and instructions,
cache misses and branch misses join it, so the kernel puts them on the PMU
together and ratios between them (IPC, misses per 1K instructions) come
from the same slices. Counts are charged to a process when one of its
threads switches out. A slice still running when counting stops is
charged to no one, so a task that never switches out during the capture
counts little or nothing.

Every figure is either a measurement or stated as unavailable, never a 0
standing for "unknown":

- An event the CPU cannot count (a VM without a PMU, an event the CPU
  lacks) prints `not available (<reason>)`, with the error from
  `perf_event_open`. The other events still count.
- An event that was enabled but never on the PMU (too few hardware
  counters for the group) is `not available (never scheduled)`.
- A multiplexed event prints its raw count, then the count scaled to the
  whole time it was enabled, per slice, and the share of that time it ran:
  `Total Cache Misses: 30 (estimate 120, counted 25.0% of the time)`.
- The estimate covers only slices where the event ran at least once. An
  event that was also enabled in slices where it never ran is marked
  incomplete: `(estimate 60, counted 50.0% of the time; incomplete:
  estimate leaves out slices where it never ran)`.
- If slices were lost (a failed read, a gap, or a process that found no
  room in the accumulation map), an `Incomplete:` line counts them, and
  every figure is marked incomplete.
- Figures read while the capture is still counting (before it stops) are
  marked incomplete too, `read while still counting`: the totals are
  copied while they are being updated, so one process's events need not
  cover the same slices. The figures at the end of a capture are read
  after counting stops.

With `-a`, the system-wide block sums the processes the capture admitted
(every process except the idle task and kernel threads), not all CPU
activity, and says so in a `Scope:` line.

`--pmu-output <file>.json` writes the same figures as JSON. Any other
name, including `auto`, writes the text.

```json
{
  "scope": "process",
  "window_ns": 2010484259,
  "excludes": "slices still running when counting stopped; counts are charged when a task switches out",
  "processes": [
    {
      "pid": 357, "comm": "myapp", "status": "ok",
      "loss": {"read_errors": 0, "gaps": 0, "gap_enabled_ns": 0, "insert_failures": 0, "freeze_incomplete": false,
               "live_read": false},
      "events": {
        "cycles": {"status": "ok", "raw": 1433439984, "estimate": 1433439984, "coverage": 1,
                   "enabled_ns": 282771728, "running_ns": 282771728, "unmeasured_ns": 0},
        "branch_misses": {"status": "unavailable", "enabled_ns": 0, "running_ns": 0,
                          "unmeasured_ns": 0, "reason": "operation not supported"}
      },
      "ratios": {"ipc": {"status": "ok", "value": 5.12}}
    }
  ]
}
```

- `status` is `ok`, `incomplete` (slices were lost; see `loss`) or
  `unavailable` (with a `reason`). An unavailable event has no `raw`,
  `estimate` or `coverage`.
- `estimate` scales each slice's count by enabled over running time;
  `coverage` is running over enabled time. `enabled_ns` sums CPU time
  over the process's threads, so it can exceed `window_ns`.
- A ratio is present only when both of its events were measured and the
  denominator counted something. Its `status` is the worse of the two.
- With `-a` there is an `admitted` block with the sum over processes, and
  `scope` is `admitted processes`.

## pprof fidelity

CPU and off-CPU profiles are full-fidelity pprof: every `Mapping` carries the absolute path, GNU build-id, and file offsets; every `Location` is keyed by file offset (not symbol name) so cross-run diffing and sample-PGO converters work. `[kernel]` and `[jit]` sentinels handle the special cases. Tags from `--tag key=value` land as profile-level comments; k8s identity labels (when running in a pod) attach per-sample.

```bash
go tool pprof myapp-202604021430-on-cpu.pb.gz
```

With `--debuginfod-url` configured, pprof comes back fully symbolized —
function names + source `:line` — even when debug info isn't present
locally. See [docs/debuginfod-symbolization.md](debuginfod-symbolization.md).

## PMU output

On-CPU time, runqueue latency, context-switch reasons, hardware counters (cycles, instructions, cache misses), and derived metrics (IPC, cache miss rate).

Example:
```
=== PMU Metrics (PID: 84228) ===
Samples: 26358

On-CPU Time (time slice per context switch):
  Min:    0.003 ms
  P50:    0.071 ms
  P99:    9.183 ms

Runqueue Latency (time waiting for CPU):
  Min:    0.001 ms
  P50:    0.012 ms
  P99:    0.850 ms

Context Switch Reasons:
  Preempted (running):     45.2%  (11912 times)
  Voluntary (sleep/mutex): 42.1%  (11095 times)
  I/O Wait (D state):      12.7%  (3351 times)

Hardware Counters:
  IPC (Instr/Cycle):  2.342
  Cache Misses/1K:    0.022
```

---
