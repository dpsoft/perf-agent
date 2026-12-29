# perf-agent-mcp

`perf-agent-mcp` is an MCP server that lets an AI agent read perf-agent profiles and, if you allow it, capture new ones. The agent can then run a full loop on its own: capture, find the hot path, change the code, capture again and compare.

It speaks MCP over stdio, works offline and holds no privileges. Every figure an agent puts on a page is checked against the profile first.

![Claude Code profiling a PyTorch training script through perf-agent-mcp: one capture of CPU, off-CPU and GPU, the hot function, a code change, a second capture compared with the first](mcp-before-after.gif)

*A real run: Claude Code captures CPU, off-CPU and GPU, finds the slow Python preprocessing, changes the code, captures again with `compare_with` and reads the diff.*

## Quick start

It is not in the release archives or images; build it from source:

```bash
go build -o perf-agent-mcp ./cmd/perf-agent-mcp
```

Register it with Claude Code, read-only:

```bash
claude mcp add perf-agent -- /path/to/perf-agent-mcp --profiles ~/profiles --output ~/profiles/pages
```

To let the agent capture too, add `--perf-agent /path/to/perf-agent`, a perf-agent binary with its capabilities set (see [Capturing](#capturing)). Add `--gpu-shim /path/to/libperfagent-gpu-nvidia.so` for GPU captures.

Any other MCP client: run the same command line as a stdio server.

## Tools

| Tool | What it does |
|---|---|
| `open` | Open a profile (and its GPU executions log). Returns a handle and the profile's views. |
| `top` | The hottest functions or call-tree nodes. |
| `path` | The full stack of one node. |
| `sandwich` | Callers and callees of one function. |
| `gpu_kernels_for` | The GPU kernels a launch started. |
| `facts` | Every figure the engine knows about one node. |
| `diff` | Compare two profiles of the same view. |
| `source` | The source lines of a node, and whether they match the profiled build. |
| `render_flamegraph` | Write a flame graph page with the agent's explanations. |
| `capture` | Profile a running process or a command. Returns a job id at once. |
| `capture_wait` | Wait up to 45 s for a capture and get its result. |
| `capture_cancel` | Cancel a capture. |
| `capture_list` | The captures on disk, grouped in series. |
| `counters` | The hardware counters of a capture taken with `pmu`: IPC, cycles, instructions, cache and branch misses per process. |

The server also serves a guide for the agent, as the `perf-agent-guide` prompt and the `perf-agent://guide` resource. The guide covers call order, argument formats and the claim rules.

### Checked explanations

`render_flamegraph` takes explanations whose numbers are structured claims: which metric, which node, which value. The engine computes each value itself and compares. If any claim is wrong, no page is written: the agent gets the list of failures with the correct values, and tries again. The page counts the checked figures and marks any other number as unchecked.

## Capturing

With `--perf-agent`, the server runs your perf-agent binary as a child for a bounded time. The server itself never loads BPF and never holds a capability.

### Setup

1. Build perf-agent with `make build` and give it its capabilities:

   ```bash
   sudo setcap cap_bpf,cap_perfmon,cap_sys_ptrace,cap_checkpoint_restore,cap_syslog+ep /path/to/perf-agent
   ```

   `cap_syslog` is only needed for kernel stacks.
2. Keep the binary in a directory you own, such as under `~`, **not in `/tmp`**. `/tmp` is usually mounted `nosuid`, where file capabilities do not apply.
3. Start the server as your own user, without capabilities.

The server checks the binary at start-up and before every capture. If capture cannot work, every capture tool answers `disabled` with the reason.

### The loop

```json
capture       {"command": ["/home/u/proj/bench"], "series": "parse", "label": "base", "duration": "20s", "keep": true}
capture_wait  {"id": "<job>"}            → capture parse/001, with a handle per profile
… change the code, rebuild …
capture       {"command": ["/home/u/proj/bench"], "series": "parse", "label": "cand1", "compare_with": "001"}
capture_wait  {"id": "<job>"}            → the result, with the diff against 001
```

The main `capture` arguments:

| Argument | Default | Notes |
|---|---|---|
| `pid` or `command` | — | Exactly one. `command` is an argv, run without a shell. |
| `modes` | `["cpu"]` | Any of `cpu`, `offcpu`, `gpu`, `pmu`. `pmu` records hardware counters, read with `counters`. |
| `duration` | `10s` | Up to `Capture.MaxDuration` (30 s). |
| `sample_rate` | 99 | Hz. |
| `series`, `label` | `adhoc`, `run` | Name the loop and the capture in it, such as `parse` and `base`. |
| `compare_with` | — | An earlier capture of the series. The new one reuses its settings, so the two are comparable. |
| `keep` | false | Never delete this capture, as for a baseline. |

Also `cwd`, `kernel_stacks` and `unwind`; the agent's guide has the full rules.

A failure is one JSON object with a `code`, whether it is `retryable` and when, and what to do `next`:

```json
{"error": {"code": "busy", "message": "capture job j3-3f9a is running; one capture runs at a time", "retryable": true, "retry_after": "5s", "next": "capture_wait or capture_cancel j3-3f9a"}}
```

Every code is listed in the [reference](mcp-reference.md#failure-codes).

### Hardware counters

CPU samples say where the time goes; the hardware counters say why. Low IPC (instructions per cycle) with many cache misses per thousand instructions points at memory locality; high IPC means the fix is fewer instructions. Add `pmu` to `modes`, usually with `cpu`, and call `counters` on the finished capture:

```json
{"capture": "parse/002", "scope": "process", "window_ns": 1000000000,
 "processes": [{"pid": 4242, "comm": "parse", "status": "ok",
   "events": {"cycles": {"status": "ok", "raw": 1433439984, "estimate": 1433439984, "coverage": 1, ...}, ...},
   "ratios": {"ipc": {"status": "ok", "value": 2.31}, ...}}]}
```

What each figure means, and its limits:

- `raw` is what the counter counted; `estimate` scales it for the time the CPU multiplexed it out; `coverage` is the share of the enabled time it was counted. The ratios come from the raw counts, which were all counted together.
- `unavailable`, with a `reason`, when the host cannot count the event: virtual machines and containers often expose no PMU. Never a 0.
- `incomplete` when slices were missed (a failed read, a gap, a full map, or an event that never ran in some slices); `loss` counts them. An agent cannot quote an incomplete figure.
- Counts are charged when a task switches out, so a slice still running when counting stopped is in no count, and a task that never switches out counts nothing (`excludes` says so).

The agent quotes a figure as a claim with `"scope": "process"` and `"process"` set to the PID, checked like any other: a made-up IPC is rejected. The claim is checked against the capture whose recorded profile is the one the agent opened, matched by the file's bytes.

### Where captures go

Captures are written under `<profiles>/captures` (`--captures`), each with a manifest, so a restarted server finds them again.

Old captures are deleted after 7 days (`--capture-ttl`), beyond 10 per series, or when the directory passes its 4 GiB budget. `keep: true` captures are never deleted, so keep any baseline you need to retain: only the latest baseline of each series is protected automatically. Only files the server can prove it wrote are deleted: each file must still match the size, inode and SHA-256 its manifest records. Anything else is left in place.

### Safety

- **One capture at a time**, across every server that shares the capture directory.
- **Only your processes:** a `pid` must be an ordinary process of yours, with no capabilities. It is re-checked every second, and a change discards the capture.
- **Commands** run without a shell, with `no_new_privs` and a scrubbed environment, and in a cgroup of their own when your session delegates one. `--capture-command` limits which programs may run.
- **Cleanup:** a detached reaper ends a capture's processes when the client disconnects or the server dies. Without a delegated cgroup, some descendants can survive; the result says so (see [known limits](mcp-reference.md#known-limits)).
- **No network:** the server opens no connection and no listener. A test scans the code it links to keep it that way.

A launched command still runs arbitrary code as you. The guardrails bound the agent, not malware already running as your user.

## Flags

| Flag | Meaning |
|---|---|
| `--profiles DIR` | Required. Where profiles are read from. |
| `--output DIR` | Where pages are written. Without it, `render_flamegraph` is off. |
| `--source DIR` | A source root for the `source` tool. Repeatable. |
| `--source-manifest FILE` | A source manifest. Repeatable. |
| `--source-git` | Allow read-only git probes in the source roots. On by default. |
| `--perf-agent PATH` | The capabilities-set perf-agent binary. Enables capture. |
| `--captures DIR` | The capture directory, inside the profiles root. Default `<profiles>/captures`. |
| `--capture-command PATH` | Only these programs may be launched. Repeatable. |
| `--capture-ttl AGE` | Delete unkept captures older than this. Default `168h`. `0` turns age expiry off; the count and space limits still apply. |
| `--gpu-shim PATH` | The CUPTI adapter, for `gpu` captures. |
| `--limit Name=Value` | Override a [limit](mcp-reference.md#limits). Repeatable. |
| `--version` | Print the version. |

Files are opened only inside the profiles, source, output and capture roots. Pages are never written over an existing file.

## Agent skill

`skills/perf-agent-mcp/SKILL.md` tells an agent when to use these tools and in what order. It works with Claude Code and Codex:

```sh
ln -s "$PWD/skills/perf-agent-mcp" ~/.claude/skills/perf-agent-mcp   # Claude Code
ln -s "$PWD/skills/perf-agent-mcp" ~/.agents/skills/perf-agent-mcp   # Codex
```

## Evals

`scripts/mcp-evals.sh` runs a fixed set of questions through `claude -p` over synthetic profiles and checks the pages it writes. It costs tokens, so it runs by hand, not in CI.
