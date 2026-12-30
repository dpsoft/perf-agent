# perf-agent-mcp reference

The details behind [perf-agent-mcp](mcp.md): failure codes, limits, source statuses and what the server may do on the machine.

## Failure codes

A capture failure is an `isError` result holding one JSON object: `code`, `message`, `retryable`, `retry_after` (when retryable, in whole seconds) and `next`. A failed capture keeps no profile; its manifest records the code, so `capture_list` shows it.

| Code | Retryable | Meaning, and what `next` says |
|---|---|---|
| `disabled` | no | Capture is off: no `--perf-agent`, or why it is disabled; `gpu` without `--gpu-shim` |
| `invalid_argument` | no | Names the argument and the valid range; also too many kept captures, and a command that cannot be executed |
| `incomparable` | no | A setting differs from the `compare_with` baseline; names it and both values |
| `unknown_baseline` | no | No usable baseline with that id in the series: none, a failed or interrupted one, one whose files no longer verify, or settings this server cannot read; lists the series' last ok ids |
| `busy` | yes | Another capture holds the slot or the captures lock; names the holder. `retry_after` is at most 5s |
| `unknown_capture` | no | No job or manifest with that id (a capture still being written answers `in_progress`); for `counters`, also counters that no longer match the manifest |
| `target_changed` | yes | The target's credentials, dumpable flag, capabilities or start time changed during the capture; it was discarded |
| `owner_mismatch` | no | The capture directory belongs to another kind of server |
| `budget` | yes | `Capture.WindowCaptures` or `Capture.WindowDuration` is used up; `retry_after` is when the window frees, rounded up to whole seconds |
| `disk` | no | `Capture.MaxStoredBytes` or `Capture.MinFreeBytes` cannot be met even after retention, or a write failed; names the series using most space |
| `exists` | no | A final name is taken; pass another `label` |
| `target_refused` | no | The target is not an ordinary process of the user's (see Guardrails) |
| `target_not_found` | no | No such PID |
| `target_exited` | no; yes when the command was never started | The target or command ended before profiling began; the output tail is included and `next` says what to change |
| `pid_reused` | yes | The PID's start time changed |
| `gpu_not_injected` | no | The `pid` target has not loaded the CUPTI adapter; restart it with `CUDA_INJECTION64_PATH`, or capture it as a command |
| `perf_agent_refused_args` | no | perf-agent exited 2: it is older or newer than this server expects |
| `perf_agent_failed` | yes, except for a missing capability | perf-agent exited 1; the stderr tail and advice |
| `perf_agent_unstartable` | no | perf-agent could not start (exit 126 or 127, a loader error) |
| `binary_changed` | no | perf-agent changed since start-up; restart the server |
| `start_timeout` | yes | perf-agent was not ready within `Capture.StartTimeout` |
| `finish_timeout` | yes | perf-agent did not finish within `Capture.FinishTimeout` |
| `too_large` | no | A file passed `Capture.MaxProfileBytes`, `Capture.MaxExeclogBytes` or the counters bound (4 MiB, or `Capture.MaxProfileBytes` when lower) while written; capture shorter or at a lower rate |
| `no_output` | yes; no when the target's exit stopped the capture | perf-agent recorded no sample of the target; `next` says what to change (add `offcpu`, give it work, or capture its new pid) |
| `stuck_child` | no | Processes survived `Capture.StopGrace`; `survivors` lists their PID, comm, start time and state. Do not retry; look at them |
| `closing` | no | The server is shutting down and starts no capture; start a new one |
| `cancelled` | no; yes when `status` is `interrupted` | The job was cancelled; `interrupted` means the server ended under it: capture again |

## Limits

Override any limit with `--limit Name=Value`; an unknown name exits 2 and lists the valid ones. Sizes are bytes.

| Name | Default |
|---|---|
| `Model.MaxRawBytes` | 268435456 (256 MiB) |
| `Model.MaxDecompressedBytes` | 1073741824 (1 GiB) |
| `Model.MaxSamples` | 5000000 |
| `Model.MaxLocations` | 5000000 |
| `Model.MaxDepth` | 8192 |
| `Model.MaxFrames` | 50000000 |
| `Model.MaxSidecarBytes` | 268435456 (256 MiB) |
| `Model.MaxSidecarRows` | 10000000 |
| `Model.MaxSidecarExecutions` | 10000000 |
| `Model.MaxMetaBytes` (sample type and unit names) | 256 |
| `Model.MaxCommentBytes` (all comments together) | 65536 (64 KiB) |
| `MaxMessageBytes` (one JSON-RPC line) | 4194304 (4 MiB) |
| `MaxResponseBytes` (one tool result) | 1048576 (1 MiB) |
| `MaxOpenHandles` | 8 |
| `MaxRows` | 200 |
| `MaxCachedDiffs` | 4 |
| `MaxDiffRows` | 500 |
| `Explain.MaxExplanations` | 64 |
| `Explain.MaxClaimsPerExplanation` | 32 |
| `Explain.MaxClaimsTotal` | 512 |
| `Explain.MaxProseBytes` | 8192 |
| `Explain.MaxHypotheses` | 8 |
| `Explain.MaxHypothesisBytes` | 2048 |
| `Explain.MaxNextBytes` | 2048 |
| `Explain.MaxTitleBytes` (the page title) | 200 |
| `MaxPageBytes` | 33554432 (32 MiB) |
| `MaxPageNodes` | 20000 |
| `MaxAttemptsPerView` | 20 |
| `MaxAttemptViews` | 64 |
| `MaxHistoryBytes` (all attempt records) | 4194304 (4 MiB) |
| `MaxPublications` (live page publications kept) | 8 |
| `MaxRetainedBytes` (estimated memory the live page's publications keep, not a physical cap: the heap can reach about twice it; at least `MaxPageBytes`); used by the live page engine, not by the stdio server | 2147483648 (2 GiB) |
| `MaxPageClients` (live page streams at once) | 4 |
| `Source.MaxFileBytes` | 8388608 (8 MiB) |
| `Source.MaxLineBytes` | 512 |
| `Source.MaxContext` | 50 |
| `Source.MaxWalkEntries` | 200000 |
| `Source.MaxManifestBytes` | 16777216 (16 MiB) |
| `Source.GitTimeout` | 5s (a duration) |


### Capture limits

A value over its ceiling, or one that does not fit the limit it depends on, is refused at start-up. A limit left at its default is fitted to the one it depends on instead, and the server logs `capture limit fitted`.

| Name | Default | Ceiling | Meaning |
|---|---|---|---|
| `Capture.MaxDuration` | 30s | 5m | The longest `duration` |
| `Capture.MaxSampleRate` | 1000 | 10000 | The highest `sample_rate`, in Hz |
| `Capture.StartTimeout` | 15s | 5m | perf-agent's start, to its readiness line; `start_timeout` |
| `Capture.FinishTimeout` | 30s | 10m | perf-agent's finish after the capture's end; `finish_timeout` |
| `Capture.StopGrace` | 5s | 30s | How long a stopped child gets before SIGKILL; then survivors are `stuck_child` |
| `Capture.TTL` | 168h (7 days) | — | Retention's age limit for unkept captures; 0 means none |
| `Capture.KeepPerSeries` | 10 | — | Unkept captures retained per series, newest first; failures have a budget of the same size. Captures open in this server's store are kept beyond it |
| `Capture.MaxKeptPerSeries` | 4 | — | `keep: true` captures per series; one more is `invalid_argument` |
| `Capture.CompareRows` | 20 | `MaxDiffRows` | Diff rows per view in a `compare_with` result |
| `Capture.MaxJobs` | 32 | — | Finished jobs kept in memory, least recently used first |
| `Capture.MaxJobBytes` | 4194304 (4 MiB) | — | Bytes of finished results kept in memory; the newest is always kept, so the bound is this plus one result. A job whose commit is undecided is never evicted |
| `Capture.WindowCaptures` | 60 | — | Captures started per rolling hour; `budget` |
| `Capture.WindowDuration` | 30m | — | Capture time per rolling hour, at least `Capture.MaxDuration`; a capture reserves its duration and is charged what it profiled; `budget` |
| `Capture.MaxOutputTail` | 2048 (2 KiB) | 65536 | Bytes of each output stream a result returns |
| `Capture.MaxProfileBytes` | 268435456 (256 MiB, `Model.MaxRawBytes`) | `Model.MaxRawBytes` | Each profile perf-agent writes; a larger one is killed while written (`too_large`) |
| `Capture.MaxExeclogBytes` | 268435456 (256 MiB, `Model.MaxSidecarBytes`) | `Model.MaxSidecarBytes` | The GPU executions log, likewise |
| `Capture.MaxStoredBytes` | 4294967296 (4 GiB) | — | The capture directory's total size; retention makes room first, then `disk` |
| `Capture.MinFreeBytes` | 1073741824 (1 GiB) | — | Free space the capture directory's filesystem must have before a capture; `disk` |

## Source statuses

What the `source` tool says about how a file relates to the profiled build.

| Status | Meaning |
|---|---|
| `build_verified` | A manifest ties the file to the build. A PC-sampled (`gpu_pc`) line is verified only by a manifest naming the capture id. |
| `user_selected` | The file is in a git checkout under the named source root and matches its committed blob. |
| `source_unverified` | The file exists but nothing ties it to the profiled build; the reason says why. |
| `ambiguous` | Several candidate files (at most 16 are listed). |
| `unresolved` | No file was found, or the file could not be read. |

## What the server may do on the machine

- It opens no outgoing connection and no listener, and starts no process except at reviewed sites: the read-only `git` probe in `git.go` (`exec.LookPath("git")`), and for capture `exec_linux.go`, whose `selfCommand` re-runs this binary as a capture's reaper or launcher and whose `startPerfAgent` runs the verified perf-agent, and `launch_linux.go`, whose `syscall.Exec` runs the command after `PR_SET_NO_NEW_PRIVS`, and whose reaper sets `PR_SET_CHILD_SUBREAPER`. A test scans every non-standard package the binary links and holds those sites to these shapes. It is drift protection for review, not a defence against a committer set on evading it.
- It writes only pages under `--output` and captures in the capture directory, plus a launched command's cgroup (`perf-agent-mcp-<id>`, in a delegated cgroup v2 subtree).
- Retention deletes only inside the capture directory, and only files whose device, inode, size and SHA-256 still match their manifest, and their inode generation where the filesystem reports one. On filesystems without generations, and for captures recorded before them, the check uses the other fields only. It moves each file to a quarantine name and checks it again right before the unlink.

## Known limits

- A launched command is arbitrary code as the user. `--capture-command` narrows what may run, but an allowed interpreter still runs anything.
- A target that turns privileged between two checks (one per second) can be profiled until the next one.
- Cleanup is bounded, not guaranteed. Without a delegated cgroup v2 subtree the reaper falls back to a child subreaper, and failing that to the command's process group, so descendants can survive; the result says so. Processes that survive `Capture.StopGrace` are reported as `stuck_child`. Killing both the server and its reaper (`kill -9`) leaves the capture's processes running.
- A crash mid-write can leave a temporary or quarantined file that nothing proves the server made. It is never deleted automatically; `capture_list` counts it under `leftovers`, so remove it by hand.
- `Capture.WindowCaptures` and `Capture.WindowDuration` count per server process; restarting the server resets them.
- After a remount that changes the device number (some btrfs subvolumes), retention can no longer prove captures are its own and keeps them.
