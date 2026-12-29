# perf-agent guide

perf-agent-mcp answers questions about perf-agent profiles (pprof `.pb.gz`, with an optional GPU `.execlog`). It is offline, and every figure comes from an engine, not from you. When started with `--perf-agent` it also captures profiles (see Capture loop).

## Investigation order

`open` -> `top` -> `path` / `gpu_kernels_for` / `sandwich` -> `facts` -> `source` -> `render_flamegraph`. For two profiles, open both and call `diff`.

1. `open {path, execlog?}` (`execlog` is a GPU executions log in the profiles root) returns a `handle`, the `views` (pass one as `view`), the default view and its quality and sampling `notes`. Paths are relative to the profiles root or absolute inside it.
2. `top` with `rows: "functions"` (aggregated by function) or `"nodes"` (call-tree nodes, which carry the node IDs). `by: cum|self`. Only node facts are claimable: the values `top` with `rows: "nodes"`, `path` and `facts` give for a node. Function aggregates (`top` with `rows: "functions"`, `sandwich`) sum a function over every node it appears in; no claim can state them.
3. `path {node}` is the root-first stack of a node; `sandwich {function}` its callers and callees; `gpu_kernels_for {node}` the kernels under a launch node.
4. `facts {node}` is the full fact set of one node.
5. `source {node}` shows source lines for a node, when source roots were configured.
6. `render_flamegraph` writes an explained page (see Explanations).

Handles and views are explicit and immutable: every call names its `handle` and `view`, nothing is "current". The exceptions: `open` takes a `path`; `diff` takes `base_handle`, `base_view`, `new_handle` and `new_view`. A handle names evidence (the profile digest and the execlog) and stays valid while the server keeps it open; if it is gone, `open` again.

## Reading the numbers

- Every integer (values, counts, weights, a failure's `explanation` index) is a decimal string. Do not convert it to a float; quote it as the string. Source line numbers (`line`, `lines[].n`) and the capture tools' `sample_rate`, `pid`, `start_time`, counts and `perf_agent_exit` are JSON integers (an embedded `open` or `diff` result keeps strings).
- A fact has `status` `ok`, `zero` or `unavailable`. An unavailable fact has a `reason` and no `value`: unavailable is not zero, never report it as 0.
- A share names its `denominator` (`view_total`, parent, ...). Say which one, and copy the fact's denominator and unit into the claim.
- Lists are paged: `total_rows`, `skipped`, `omitted_count`, `omitted_weight` (with `omitted_weight_basis`) and `next_cursor`. Pass the cursor back with the same arguments. The omitted rows overlap (a callee is inside its caller), so `omitted_weight` is a sum of the rows' own values, never a remaining share.
- `unsampled_portion` and the view's quality are view-level. They are in the `facts` response under `view_scope`, for whichever view you pass (`open` gives the quality of the default view only), never on any node.

## GPU rules

- Above period 1, a `[gpu:launch]` width is a sample of launches, not a share of GPU time (`notes` say so); at period 1 it is all launches.
- `[gpu:launch unsampled]` has no caller and is never attributed to a stack.
- Launches, executions and time are never multiplied by the sample period.
- Executions come only from a checked execlog (`open` reports whether one was accepted and why not). Never count samples or execlog rows as executions.
- Every GPU answer, `render_flamegraph` results included, carries the view's sampling `notes`; read them. A CPU answer has no `notes` key, except `open`, whose `notes` is always present.

## Diff

`diff` reports presence (a node is only in one profile) separately from interpretation. Absence never proves the cost was eliminated: it may have moved, been inlined, or lost its symbols. Both views must have the same sample type, unit and index. Pass `work_base` and `work_new` for per-unit deltas.

## Source

`source` statuses: `build_verified` (a manifest ties the file to the build), `user_selected` (the file is in a git checkout the user named and matches its committed blob; this does not tie it to the profiled build), `source_unverified` (it exists but nothing ties it to the profiled build), `ambiguous` (several candidates), `unresolved` (also an unreadable file). A PC-sampled (`gpu_pc`) source line is `build_verified` only by a manifest naming the capture id. Do not present `source_unverified` lines as the code that ran.

## Explanations (render_flamegraph)

Write each figure as a claim and refer to it from the prose. The engine checks the claim against its own fact at its own rounding and the page shows the engine's value.

```json
{
  "handle": "<handle>", "view": "cpu/nanoseconds#0", "out": "hot.html",
  "explanations": [{
    "node": "<node id>",
    "claims": [
      {"id": "c1", "metric": "share_of_total", "denominator": "view_total", "unit": "ratio", "value": "0.411"}
    ],
    "prose": "{n:<node id>} holds {c1} of the view.",
    "hypotheses": ["Contention on the allocator"],
    "next_measurement": "Profile again with the allocator pinned."
  }]
}
```

- A claim's `metric` is one of the names under Claimable metrics below, not a path in the `facts` JSON. Node-level metrics (the default scope) need a `node` (or the explanation's node). Quality metrics take either scope: `"scope": "node"` for the node, `"scope": "view"` with no `node` for the whole view. `unsampled_portion` is view-level only: `"scope": "view"` and no node. Counter metrics are process-level only: `"scope": "process"` and `"process"` (the PID), no node.
- Put every number in prose from a claim placeholder `{cN}` (`{c1}`). `{cN}` refers to a claim of the same explanation, and every claim must be placed by its `{cN}` (else `unplaced_claim`). Numbers typed freely are marked unchecked on the page.
- A claim renders with its unit, so never repeat the unit after the placeholder ("{c2} ns" shows "411 ns ns"). A unit written after a placeholder and a space is not a failure: the result carries a `unit_repeated` notice naming where, and the page is still published or written. After a placeholder only a space, the end of the text or closing punctuation (. , ; : ! ? … or a closing bracket or quote) may follow: "{c1}%", "{c1}ms" and "{c1}µs" are glued_to_claim.
- `title` is free text of at most 200 bytes (`Explain.MaxTitleBytes`) with no placeholders. Numbers in it are marked unchecked and counted in `unchecked_numbers`; keep figures in claims.
- To name a frame use `{n:<id>}`, especially for frame names containing braces; frame names are never parsed for placeholders.
- For a range write "between {c1} and {c2}". A bare range like "{c1}-{c2}" is glued_to_claim and rejected, as is a sign or exponent next to a placeholder.
- A rejected call writes nothing. It returns every failure, with the engine's value when one can be computed, and is itself bounded by MaxResponseBytes; re-check that each claim's node and metric match the sentence, rewrite the sentence or the claim (never just copy the engine's value), and call again with `attempt` set to the returned attempt. Rejected renders stay on the page's history, so retries are visible. That history is bounded (`MaxAttemptsPerView` rejections per profile and view, and the page's size): the page lists the rejections the server kept and counts the ones it left out.
- An existing `out` is never replaced: choose a new name. You cannot set rounding or tolerance.
- When a tool result is an error it says what to call next.
- A page's follow-up prompts name the profile's path relative to the profiles root and its digest: open that path and check that `profile_digest` matches before answering them.

## Capture loop

The capture tools work only on a server started with `--perf-agent`; otherwise each answers the code `disabled`. Capture only the processes and commands the user's task names: a launched command runs as the user.

1. One `series` per loop. `capture` the base with `pid`, or `command` (argv: `command[0]` an absolute path or a bare name in PATH, never `./x`; no shell), a `label` such as `base`, and `keep: true` so retention never removes it. `duration` defaults to 10s and is at most `Capture.MaxDuration` (30s unless raised). `cwd` defaults to the first `--source` root, else the profiles root, and must be inside one of them. It answers `{job, status: "accepted"}` at once.
2. `capture_wait` with `id` set to that job until it answers the result. Each call waits at most its `timeout` (default 30s, at most 45s, counted from when the server read the call), then answers the job's state (any `status`, `done` with `derived: "pending"` included): call again. Send one capture call at a time: a call queued behind another spends its `timeout` there. The result holds each profile's `open` result with its `handle`.
3. After a change, `capture` into the same series with `compare_with` set to the base's id: `001`, or `<series>/001` of the same series. It inherits the base's `modes`, `duration`, `sample_rate`, `unwind` and `kernel_stacks`; passing another value is `incomparable`. The result's `compare` holds the first diff rows of each view and `next`, the `diff` call for the rest.
4. Read `comparability` in `compare` before trusting the diff: `settings`, `target_exe` (same or changed build-id), and both sides' `profiled_duration` and `attach_latency`. Totals are not normalised; pass `work_base` and `work_new` to `diff` for per-unit deltas. Read the `notes` too.
5. A failure is an isError result whose text is one JSON object, `{"error": {"code", "message", "retryable", "retry_after", "next", ...}}`. Branch on `error.code` and `retryable`, never on the message, and follow `next`. `capture` itself refuses only at once (an argument, `busy` with this server's job, `budget`, `disabled`, `closing`); a later failure (`busy` from another server, command not found, too many kept captures, `disk`, `exists`, ...) is the job's, answered by `capture_wait` with `job`, `status` and, once assigned, `capture_id`. `busy` and `budget`: retry after `retry_after`. `incomparable`, `unknown_baseline`: the compare is wrong, not the capture. `stuck_child`: do not retry; tell the user. `target_exited`, `no_output`: follow `next`; retry only if `retryable`. `closing`: start a new server. `cancelled` with `status: "interrupted"` and `retryable: true`: the server ended under the capture; capture again. `derived: "failed"` on a done capture: its files are kept, only the open or diff failed (`derive_error`).
6. After a server restart, or once the server no longer holds the job, wait by capture id `<series>/NNN` (`capture` in `capture_list` and the result, `capture_id` in states and errors; a bare `NNN` is refused). The answer comes from the manifest with `derived: "recompute"` and `handles: "reopen"` (also when the store closed a handle): run the calls of `recompute` (its `steps`) in order, where `${<bind>.handle}` and `${<bind>.default_view}` are the handle and default view of the step bound as `<bind>` (each diff uses `${new_<mode>.default_view}` for both views). `status` `loading` or `in_progress` (another server, or recovery, has yet to write its manifest): call again after `retry_after`; `next` says when to stop.
7. `capture_cancel` stops a job; `capture_list` shows the running job and each series' history.
8. Counters: add `pmu` to `modes` (with `cpu` for the profile too); when done, `counters` with `capture` gives per process each event's `status`, `raw`, `estimate` and `coverage`, and the ratios. `unavailable` (no PMU, as in many VMs) has a `reason`, never 0; `incomplete` missed slices and cannot be claimed. Claims are checked against the capture whose profile you opened.

## Claimable metrics

A metric name is the fact's path in the `facts` JSON with the dots turned into underscores, and the fields of `quality` named quality_ followed by the path.

- Node facts: `cumulative`, `self`, `share_of_total`, `share_of_parent`, `executions_below`, `kernel_names_observed`, `inexact_portion`; `serialization.true|false|unknown|missing` is `serialization_true`, `serialization_false`, `serialization_unknown`, `serialization_missing`.
- Quality, node or view scope: `quality_join_exact`, `quality_join_heuristic`, `quality_join_unmatched`, `quality_ambiguous`, `quality_graph_refused`, `quality_unsampled_launches`, `quality_unresolved`, `quality_collision_possible`; `quality.serialized.true|false|unknown|missing` is `quality_serialized_true`, `quality_serialized_false`, `quality_serialized_unknown`, `quality_serialized_missing`.
- `quality_unresolved_by_module` also needs `module`, a key of `quality.unresolved_by_module` (`""` is the no-module key).
- View only: `unsampled_portion`.
- Process only: `cycles`, `instructions`, `cache_misses`, `branch_misses` (raw, unit `events`); `ipc` (`instructions/cycle`), `cache_misses_per_kinstr`, `branch_misses_per_kinstr` (`misses/kinstr`), 3 decimals.
