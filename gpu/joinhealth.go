package gpu

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	joinHealthPrefix  = "gpu join"
	joinAnomalyPrefix = "gpu join ANOMALY"
)

// plural renders "1 launch" / "2 launches". These lines are read by a person
// under time pressure, and "1 launches" reads like a formatting bug in a
// line whose entire job is to be believed.
func plural(n uint64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.FormatUint(n, 10) + " " + many
}

// JoinHealth renders a Snapshot's join and loss counters as operator-facing
// lines: element 0 is always a one-line summary, then any STANDING WARNINGS
// (see PCSamplingStandingWarning — Tier A's whole-run perturbation notice),
// then one line per anomaly. The summary's trailing counts agree with both
// groups, so len(lines)-1 is always warnings+anomalies. Callers log them one
// per line (see cmd/gpu-stub-profile, cmd/gpu-cuda-profile).
//
// A standing warning is not an anomaly and is kept apart from them on
// purpose: an anomaly is something that went wrong, while a warning is a
// consequence of what the operator deliberately asked for. Both are printed
// on every render — the warning especially, because a perturbation notice
// shown once at startup has scrolled away long before the profile it applies
// to is read.
//
// The shape is deliberate. Printing the whole counter set on every run - the
// obvious `%+v` - is what makes a rising UnmatchedExecutionCount invisible:
// a line that is a wall of zeros on every healthy run trains the reader to
// skip it, and then it is skipped on the one run that mattered. So the
// healthy case collapses to a single short sentence with no zero-valued
// fields in it at all, and anything anomalous is spelled out on its own
// line, each with a few words of what the number means when it is bad. The
// anomalous case is *longer* than the healthy case, which is the property
// that makes it noticed.
//
// The summary's trailing "no anomalies" / "N anomalies" is the only derived
// figure here, and it is derived so that it cannot read green when things
// are worst: it is a count of raised conditions, so it reads 0 only when
// every condition is unraised, and it grows monotonically as more go wrong.
// The degenerate worst case - nothing arrived at all - is itself one of the
// conditions ("no executions in this snapshot"), so an empty snapshot
// reports an anomaly rather than the vacuous "all exact" that a ratio-based
// health figure would print for 0/0.
//
// Scope. This covers what Snapshot knows: the join, the launch cache, the
// timeline's own bounded stores, and (when the caller populated it via
// CountingSink.SnapshotWith) admission. It cannot see loss upstream of the
// sink - a full ringbuf, a batch the BPF program could not deliver - which
// is gpuprobe.Stats's business and is logged separately by both drivers.
// "no anomalies" therefore means the join is clean, not that nothing was
// lost on the way to it.
//
// Time scales differ between the fields quoted here and are labelled as
// such: JoinStats is per-snapshot (Timeline resets its launch counter on
// every Snapshot call), while LaunchCacheStats and TimelineDropStats are
// cumulative over the Timeline's life. Both drivers snapshot exactly once,
// at the end, so the two coincide there; a caller that snapshots
// periodically should read the eviction counters as running totals.
func JoinHealth(snap Snapshot) []string {
	return JoinHealthWith(snap, ProjectionStats{})
}

// JoinHealthWith is JoinHealth plus what the projection itself dropped.
//
// The split exists because ProjectionStats is not in the Snapshot and cannot
// be: it is produced by ProjectExecutionsWith, which runs after the snapshot
// is taken. It is the same shape as SinkStats, which Timeline also cannot see
// and which a caller supplies through CountingSink.SnapshotWith.
//
// The zero value is the "nothing was suppressed" reading, which is also what
// JoinHealth passes, so a caller that does not project through
// ProjectExecutionsWith reports no suppression - correctly, since without that
// call nothing suppressed anything.
func JoinHealthWith(snap Snapshot, proj ProjectionStats) []string {
	// Warnings BEFORE anomalies, for the same reason the serialization
	// anomaly is raised before the join ones: they qualify the numbers
	// themselves rather than what those numbers were attributed to. A
	// perturbed measurement joined perfectly is still a perturbed
	// measurement, and a reader who stops after the first two lines must have
	// been told that.
	warnings := PCSamplingStandingWarning(snap.PCSampling)
	anomalies := joinAnomalies(snap, proj)
	out := make([]string, 0, 1+len(warnings)+len(anomalies))
	out = append(out, joinSummary(snap, len(warnings), len(anomalies)))
	out = append(out, warnings...)
	return append(out, anomalies...)
}

// joinSummary is the always-printed line. len(snap.Executions), not a
// JoinStats field, is the execution total: the three join outcomes are
// mutually exclusive and sum to it, so quoting the slice length keeps the
// parenthesised breakdown checkable against a figure that does not come
// from the same counters it is auditing. joinAnomalies performs that check
// rather than leaving it to the reader's arithmetic.
func joinSummary(snap Snapshot, warnings, anomalies int) string {
	js := snap.JoinStats
	execs := uint64(len(snap.Executions))

	var b strings.Builder
	b.WriteString(joinHealthPrefix + ": ")
	switch {
	case execs == 0:
		b.WriteString("no executions")
	case js.ExactExecutionJoinCount == execs:
		fmt.Fprintf(&b, "%s, all exact", plural(execs, "execution", "executions"))
	default:
		fmt.Fprintf(&b, "%s (%d exact, %d heuristic, %d unmatched)",
			plural(execs, "execution", "executions"), js.ExactExecutionJoinCount,
			js.HeuristicExecutionJoinCount, js.UnmatchedExecutionCount)
	}

	switch {
	case js.LaunchCount == 0:
		b.WriteString("; no launches")
	case js.UnmatchedLaunchCount == 0:
		fmt.Fprintf(&b, "; %s, all matched", plural(js.LaunchCount, "launch", "launches"))
	default:
		fmt.Fprintf(&b, "; %s (%d matched, %d unmatched)",
			plural(js.LaunchCount, "launch", "launches"),
			js.MatchedLaunchCount, js.UnmatchedLaunchCount)
	}

	fmt.Fprintf(&b, "; cache %d live", snap.LaunchCache.Live)

	// PC samples are optional on this pipeline (CUPTI's continuous mode
	// emits them, the stub does not), so the clause appears only when there
	// were any - a permanent "0 attributed, 0 pending" would be exactly the
	// zero-valued noise this format exists to avoid.
	if snap.AttributedPCSamples > 0 || snap.PendingSamples > 0 {
		fmt.Fprintf(&b, "; pc samples %d attributed, %d pending",
			snap.AttributedPCSamples, snap.PendingSamples)
		// The split by index is printed only when both are actually in play.
		// A pure Tier A run (every sample exact) and a pure Tier B run (every
		// sample through the module) each need one number, not two, and
		// printing "0 by kernel" on every CUPTI run is the zero-valued noise
		// this format exists to avoid.
		if snap.PCJoin.AttributedExact > 0 && snap.PCJoin.AttributedKernel > 0 {
			fmt.Fprintf(&b, " (%d exact, %d by kernel)",
				snap.PCJoin.AttributedExact, snap.PCJoin.AttributedKernel)
		} else if snap.PCJoin.AttributedKernel > 0 {
			b.WriteString(" by kernel")
		}
	}

	// Its own clause rather than folded into the one above, for the same
	// reason it has its own counter: these samples carried no correlation, so
	// they are pending on a different index under different bounds, and a
	// reader who sees one number cannot tell which. Continuous-mode
	// collection is optional and off by default, so the clause is absent
	// entirely when nothing produced such samples.
	if snap.PendingModuleSamples > 0 {
		fmt.Fprintf(&b, "; %s pending over %s",
			plural(uint64(snap.PendingModuleSamples), "correlation-less pc sample", "correlation-less pc samples"),
			plural(uint64(snap.PendingModuleGroups), "kernel group", "kernel groups"))
	}

	// The CUDA-graph refusal, in the summary as well as in the anomaly,
	// because it changes what every other figure on this line means. Printed
	// whenever any graph execution was reported — including in Tier B, where
	// it is not an anomaly and the clause says so, since an operator reading
	// "Tier B is unaffected" once is how they learn not to look for the
	// refusal on the next run.
	if snap.GraphExecutions > 0 {
		if snap.TierAGraphRefused() {
			fmt.Fprintf(&b, "; %s from CUDA graphs — TIER A EXACT ATTRIBUTION WITHDRAWN on %d executions",
				plural(snap.GraphExecutions, "execution", "executions"), snap.ExecutionsGraphRefused)
		} else {
			fmt.Fprintf(&b, "; %s from CUDA graphs (this tier joins through the module, not the launch, and is unaffected)",
				plural(snap.GraphExecutions, "execution", "executions"))
		}
	}

	// Which tier this run selected, and only when one was. "off" is the
	// default and printing it on every run is the zero-valued noise this
	// format exists to avoid; "continuous" and "serialized" are both facts a
	// reader needs before they read anything else, because they decide what a
	// PC sample can be attributed to and whether the durations are perturbed.
	if snap.PCSampling != PCSamplingOff {
		fmt.Fprintf(&b, "; pc sampling %s", snap.PCSampling)
	}

	// The serialization disclosure, and only when there is one to make. With
	// PC sampling off or in continuous collection every execution is "false"
	// and nothing was ever serialized, so a permanent "0 serialized" clause
	// would be exactly the zero-valued noise this format avoids.
	if snap.ExecutionsSerialized > 0 || snap.ExecutionsSerializationUnknown > 0 ||
		snap.SamplingWindowsReceived > 0 {
		fmt.Fprintf(&b, "; serialization %d true, %d false, %d unknown over %s",
			snap.ExecutionsSerialized, snap.ExecutionsNotSerialized,
			snap.ExecutionsSerializationUnknown,
			plural(uint64(snap.SamplingWindowsHeld), "burst", "bursts"))
	}

	// Counted, and counted in LINES, so that the trailing figures still add
	// up to exactly what follows the summary: len(lines)-1 == warnings +
	// anomalies. A standing warning is not an anomaly — nothing went wrong,
	// the operator asked for it — but it is not free either, and a summary
	// that said "no anomalies" while four lines of perturbation warning
	// followed it would be the reassuring half of a contradiction.
	switch warnings {
	case 0:
	case 1:
		b.WriteString("; 1 standing warning line")
	default:
		fmt.Fprintf(&b, "; %d standing warning lines", warnings)
	}

	switch anomalies {
	case 0:
		b.WriteString("; no anomalies")
	case 1:
		b.WriteString("; 1 anomaly")
	default:
		fmt.Fprintf(&b, "; %d anomalies", anomalies)
	}
	return b.String()
}

// joinAnomalies returns one line per raised condition, in severity order:
// nothing arrived, then the counters disagreeing with the executions in
// hand, then attribution the profile got wrong or guessed, then the
// eviction paths that caused it, then admission loss underneath.
//
// UnmatchedLaunchCount is deliberately not a condition. A launch whose
// execution has not landed yet is the normal state at any snapshot boundary
// - it is in the summary line, where it is readable, but raising it would
// fire on every healthy periodic snapshot and devalue the word "anomaly"
// for the counters that do mean something is wrong.
func joinAnomalies(snap Snapshot, proj ProjectionStats) []string {
	js, lc, dr := snap.JoinStats, snap.LaunchCache, snap.Dropped
	execs := uint64(len(snap.Executions))

	var out []string
	add := func(format string, args ...any) {
		out = append(out, joinAnomalyPrefix+": "+fmt.Sprintf(format, args...))
	}

	if execs == 0 {
		add("no executions in this snapshot — nothing was attributed at all; " +
			"check the probe attachment and the sink before reading anything below")
	}
	// The three join outcomes are mutually exclusive and every execution
	// takes exactly one of them, so they must sum to the number of
	// executions actually in the snapshot. joinSummary deliberately takes
	// its denominator from len(snap.Executions) rather than from these
	// counters precisely so the two can be compared - but a breakdown that
	// silently fails to add up is not something a reader spots by eye, and
	// unchecked it would make every figure below look authoritative while
	// being wrong. Raised first, because it is the condition that decides
	// whether the rest of the line can be believed at all.
	if outcomes := js.ExactExecutionJoinCount + js.HeuristicExecutionJoinCount +
		js.UnmatchedExecutionCount; outcomes != execs {
		add("join outcomes sum to %d but the snapshot holds %d executions — the join counters "+
			"disagree with what is actually present; treat every figure below as unreliable",
			outcomes, execs)
	}
	// The serialization disclosure's own sum identity, and it is raised in the
	// same place and for the same reason as the join one above: three
	// mutually-exclusive outcomes, every execution takes exactly one, so they
	// must add up to what is actually in the snapshot. A shortfall means an
	// execution reached the profile with no disclosure at all.
	if serialization := snap.ExecutionsSerialized + snap.ExecutionsNotSerialized +
		snap.ExecutionsSerializationUnknown; serialization != execs {
		add("serialization outcomes sum to %d but the snapshot holds %d executions — some "+
			"execution carries no gpu_serialized disclosure at all; treat every duration "+
			"in this profile as unqualified",
			serialization, execs)
	}
	// The whole point of Tier A's disclosure. Raised BEFORE the join
	// anomalies below because it qualifies the durations themselves rather
	// than what they were attributed to: a perturbed measurement joined
	// perfectly is still a perturbed measurement.
	if snap.ExecutionsSerialized > 0 {
		add("%d of %d executions ran while GPU kernels were SERIALIZED by the profiler — "+
			"their durations are inflated by the measurement and are marked "+
			"gpu_serialized=\"true\". CPU and off-CPU samples taken during those bursts are "+
			"distorted too and carry no marking at all",
			snap.ExecutionsSerialized, execs)
	}
	// No `&& SamplingWindowsReceived > 0` guard. Unknown executions are
	// reachable only under Tier A (the other two tiers answer "false"
	// unconditionally and never consult the store), and the case the guard
	// would suppress — Tier A selected, not one window record arrived, so
	// EVERY execution is "unknown" — is the worst one available, not the
	// uninteresting one. The clause names whether any window arrived instead
	// of hiding the line when none did.
	if snap.ExecutionsSerializationUnknown > 0 {
		cause := "a dropped batch, a late attach, a sequence gap, or a burst that never closed"
		if snap.SamplingWindowsReceived == 0 {
			cause = "NOT ONE window record reached the agent, though Tier A was selected — the " +
				"producer never bursted, the probe never attached, or every batch was lost"
		}
		add("%d of %d executions cannot be said to have run unperturbed — no sampling window "+
			"covers them (%s). They are marked gpu_serialized=\"unknown\" and MUST NOT be read "+
			"as \"false\"",
			snap.ExecutionsSerializationUnknown, execs, cause)
	}
	// THE CUDA-GRAPH REFUSAL. Raised immediately after the serialization
	// identity and before every other attribution clause, because it is the
	// one condition on this list that makes the counters BELOW it read green
	// while being wrong: a graph-using process joins exactly, attributes
	// exactly, evicts nothing, and bills N kernels to one call site.
	//
	// Only under Tier A. Tier B reaches a PC sample's kernel through the
	// cubin and the function index, never through the launch, so a
	// graph-launched kernel resolves to its own kernel exactly as any other
	// does and nothing about that tier is false in a graph-using process.
	// Raising it there would be a false alarm on a healthy run, which is how
	// the word "anomaly" stops being read. The count still rides on the
	// Snapshot (GraphExecutions) where a reader can find it.
	if snap.TierAGraphRefused() {
		add("%s launched from CUDA GRAPHS in %s, and Tier A (\"serialized\") PC sampling was "+
			"selected — ONE graph launch fires ONE runtime callback for N kernels and "+
			"gpu_exec_v1 carries no graph id, so those executions share one correlation and one "+
			"CPU stack. Tier A's exact-launch attribution is FALSE here while still looking "+
			"exact. It is withdrawn rather than downgraded: %d of %d executions in this "+
			"snapshot carry gpu_graph_refused=\"true\", and %s had gpu_pc_attrib turned from "+
			"\"exact\" to %q. Their durations and sample weights are real measurements and are "+
			"kept; only the attribution claim is gone. The producer has also stopped opening "+
			"bursts in that process. Re-run with --gpu-pc-sampling=continuous, which joins "+
			"through the module rather than through the launch and is unaffected by graphs",
			plural(snap.GraphExecutions, "kernel execution", "kernel executions"),
			plural(snap.GraphExecProcesses, "process", "processes"),
			snap.ExecutionsGraphRefused, execs,
			plural(snap.PCJoin.GraphRefusedAttributions, "execution", "executions"),
			PCAttribGraphRefused)
		// The pre-refusal window, reported rather than left to be inferred.
		// g_exec_from_graph is set from CUpti_ActivityKernel12.graphId on the
		// ACTIVITY path, which arrives on the producer's drain tick — up to
		// 100 ms, and one or two bursts, after the first graph kernel actually
		// ran. Executions from that window are in this snapshot and ARE marked
		// (the mark is a property of the process and applies to everything the
		// Timeline holds for it, retroactively), so a caller that snapshots
		// once at the end of a run loses nothing. A caller that snapshots
		// PERIODICALLY has already emitted the earlier snapshots, and those
		// executions left carrying gpu_pc_attrib="exact".
		if snap.ExecutionsGraphRefused > 0 {
			add("the graph refusal is RETROACTIVE within a snapshot but not across one — the " +
				"producer learns an execution came from a graph on its activity drain, up to a " +
				"drain interval after the kernel ran, so every execution this Timeline still " +
				"held is marked above, but any snapshot already EMITTED before the first graph " +
				"report arrived carries executions labelled gpu_pc_attrib=\"exact\" that this " +
				"one would have refused. A run that snapshots once, at the end, has no such " +
				"executions")
		}
	}
	if snap.GraphExecUnscoped > 0 || snap.GraphExecTrackingCapped > 0 {
		add("the CUDA-graph refusal lost its per-process scope (%d executions reported with no "+
			"pid, %d processes past the tracker's bound) and now applies to EVERY execution in "+
			"this snapshot — the safe direction, and a wider mark than the evidence supports; "+
			"have the producer set the pid on gpu_dropped_v1, or profile fewer processes at once",
			snap.GraphExecUnscoped, snap.GraphExecTrackingCapped)
	}
	if snap.SamplingWindowsOpen > 0 {
		add("%s still open — the producer stopped reporting mid-burst (a hard exit), so the "+
			"end of the burst is unknown and every execution from its start onward is "+
			"gpu_serialized=\"unknown\"",
			plural(uint64(snap.SamplingWindowsOpen), "sampling window", "sampling windows"))
	}
	if dr.EvictedSamplingWindows > 0 {
		add("%s evicted from the serialization disclosure store — executions that far back "+
			"degrade from \"false\" to \"unknown\"; raise "+
			"TimelineConfig.MaxSamplingWindowsPerPID or snapshot more often",
			plural(dr.EvictedSamplingWindows, "sampling window", "sampling windows"))
	}
	if js.UnmatchedExecutionCount > 0 {
		add("%d of %d executions unmatched — GPU time arrived with no launch to attach it to; "+
			"it is in the profile under %s carrying no CPU stack",
			js.UnmatchedExecutionCount, execs, FrameLaunchUnsampled)
	}
	if js.HeuristicExecutionJoinCount > 0 {
		add("%d of %d executions joined heuristically — matched on queue, kernel name and timing "+
			"rather than vendor correlation; the CPU stack may be another launch's from the same process",
			js.HeuristicExecutionJoinCount, execs)
	}
	// Issue #52's two witnesses. The first fires whenever the heuristic path
	// is entered at all, which on every backend shipping today means a
	// producer broke spec §6's "every launch and execution carries a
	// correlation" — the heuristic is meant to be dead code, and a dead path
	// that reports nothing when it wakes up is indistinguishable from one
	// nobody exercised. The second fires when the process guard actually
	// stopped a join, i.e. counts the cross-container attributions that would
	// have happened under the old, process-blind rule.
	if js.CorrelationlessExecutionCount > 0 {
		add("%d of %d executions arrived with no vendor correlation — spec §6 requires one on "+
			"every execution, so a producer is violating its own contract; these can only be "+
			"guessed at, never joined exactly",
			js.CorrelationlessExecutionCount, execs)
	}
	if js.CrossProcessHeuristicBlockedCount > 0 {
		add("%s refused because the candidate launch could not be shown to come from the same "+
			"process — those executions are unattributed rather than billed to another process's "+
			"call stack and container; have the producer set CorrelationID.PID",
			plural(js.CrossProcessHeuristicBlockedCount, "heuristic join", "heuristic joins"))
	}
	if js.AmbiguousHeuristicMatchCount > 0 {
		add("%s flagged ambiguous — more than one launch qualified and one was chosen; "+
			"these are the least trustworthy stacks in the profile",
			plural(js.AmbiguousHeuristicMatchCount, "heuristic join", "heuristic joins"))
	}
	if js.OutOfWindowDropCount > 0 {
		add("%d of the unmatched executions had a candidate launch just outside "+
			"LaunchEventJoinWindowNs — widen that window or snapshot more often",
			js.OutOfWindowDropCount)
	}
	// The capacity anomaly fires on the LOSS, not on the bound being reached.
	//
	// It used to fire on EvictedCapacity alone and assert "their executions
	// cannot join", which is untrue of most of them: LaunchCache.Get does not
	// delete, so a launch stays live long after its execution has joined, and
	// capacity eviction reaches it eventually on any run with more than
	// Capacity launches. Measured on an RTX 3090: a 20 s attach reported
	// 45,172 such evictions while projecting 111,056 samples from ~110,851
	// launches and joining every execution in its final snapshot exactly. The
	// alarm was describing a bounded LRU doing its job.
	//
	// That mattered more than noise. Attach mode has no natural end, so the
	// line fired on every long run forever, and an operator who sees the same
	// alarm every interval learns to skip it — along with the next one, which
	// is real. The advice was also actively wrong: raising Capacity moves the
	// cliff and makes resident memory grow with the length of the run, which
	// for a collector is unbounded by construction.
	//
	// EvictedCapacityUnjoined counts only launches evicted before any
	// execution found them, which is the population that genuinely reaches the
	// profile as GPU time with no CPU stack.
	if lc.EvictedCapacityUnjoined > 0 {
		capacity := fmt.Sprintf("capacity %d", lc.Capacity)
		if lc.Grown > 0 {
			capacity += fmt.Sprintf(" after growing %d times", lc.Grown)
		}
		add("launch cache evicted %s at capacity BEFORE their execution arrived (%d live, "+
			"%s, %d evicted in total) — that GPU time is in the profile with no CPU stack. "+
			"Launches waiting for their execution outnumbered the cache at this rate: raise "+
			"TimelineConfig.LaunchCache.MaxCapacity, or snapshot more often so executions "+
			"join sooner",
			plural(lc.EvictedCapacityUnjoined, "launch", "launches"), lc.Live, capacity,
			lc.EvictedCapacity)
	}
	if lc.EvictedHorizon > 0 {
		add("launch cache evicted %s past HorizonNs — they aged out before their execution "+
			"arrived; raise the horizon if kernels sit queued that long",
			plural(lc.EvictedHorizon, "launch", "launches"))
	}
	if lc.Replaced > 0 {
		add("launch cache replaced %s — the same correlation ID came back while still "+
			"live; the earlier launch and its stack are gone",
			plural(lc.Replaced, "live entry", "live entries"))
	}
	if lc.AnomalousTimestamp > 0 {
		add("%s carried an out-of-range timestamp — the producer's clock is suspect and "+
			"horizon eviction is running against a clamped anchor",
			plural(lc.AnomalousTimestamp, "launch", "launches"))
	}
	// PC-attribution quality, kept strictly apart from the heuristic-launch
	// clauses above. An execution can appear in both sets - joined to its
	// launch by vendor correlation and still carrying inferred PC samples -
	// and the two lines say different things about different joins.
	if pj := snap.PCJoin; pj.AmbiguousAttributions > 0 {
		add("%s carrying PC samples attributed by kernel with more than one execution of that "+
			"kernel in the snapshot — the stall detail is on the right kernel but not provably on "+
			"the right invocation; these samples are marked %s, which is NOT the same flag as an "+
			"ambiguous heuristic launch join",
			plural(pj.AmbiguousAttributions, "execution", "executions"), PCAttribKernelAmbiguous)
	}
	if pj := snap.PCJoin; pj.MultiDeviceProcesses > 0 {
		add("%s ran kernels on more than one device — PC samples carry no device id and one binary "+
			"has one cubin CRC on both, so their samples cannot be told apart; %s are marked %s. "+
			"PC sampling is single-GPU in this phase",
			plural(pj.MultiDeviceProcesses, "process", "processes"),
			plural(pj.MultiDeviceAttributions, "execution", "executions"),
			PCAttribKernelMultiDevice)
	}
	if pj := snap.PCJoin; pj.DeviceTrackingCapped > 0 {
		add("%s could not be admitted to the multi-device guard (it is full) and are being treated "+
			"as single-device — a second device in one of them would go unmarked",
			plural(pj.DeviceTrackingCapped, "process", "processes"))
	}
	if pj := snap.PCJoin; pj.GroupsUnresolvedName > 0 {
		add("%s could not be resolved to a device function — no cubin for that CRC reached the "+
			"agent, it was evicted, or the function index is not in its symbol table; those samples "+
			"stay pending and will age out unattributed rather than be attached to a nearby kernel",
			plural(pj.GroupsUnresolvedName, "correlation-less PC group", "correlation-less PC groups"))
	}
	if pj := snap.PCJoin; pj.GroupsNoProcess > 0 {
		add("%s arrived naming no process — every process that names none shares one key, so they "+
			"cannot be joined to any execution without risking another process's kernel; have the "+
			"producer set CorrelationID.PID",
			plural(pj.GroupsNoProcess, "correlation-less PC group", "correlation-less PC groups"))
	}
	if dr.EvictedPendingSamples > 0 {
		add("%s evicted while waiting for their execution — never attributed, so the "+
			"stall detail on those kernels is under-reported",
			plural(dr.EvictedPendingSamples, "PC sample", "PC samples"))
	}
	if dr.EvictedPendingModuleSamples > 0 {
		add("%s evicted while waiting for their kernel — these carried no correlation, so "+
			"they were grouped by module and function; the group index is too small, its "+
			"horizon too short, or their executions never arrived at all",
			plural(dr.EvictedPendingModuleSamples, "correlation-less PC sample", "correlation-less PC samples"))
	}
	if dr.EvictedExecutions > 0 {
		add("%s evicted from the timeline ring before this snapshot — that GPU time is "+
			"missing from the profile entirely; snapshot more often or raise the capacity",
			plural(dr.EvictedExecutions, "execution", "executions"))
	}
	if dr.EvictedEvents > 0 {
		add("%s evicted before this snapshot — raise TimelineConfig.EventCapacity",
			plural(dr.EvictedEvents, "timeline event", "timeline events"))
	}
	if dr.EvictedModules > 0 {
		add("%s evicted before this snapshot — kernels from evicted modules resolve to bare addresses",
			plural(dr.EvictedModules, "module", "modules"))
	}
	// Raised because the alternative is invisible. A profile whose gpu_pc
	// labels were suppressed looks exactly like a profile that never had any:
	// the samples are all there, carrying their weight, their stall reason and
	// their source line, and nothing in the pprof output says an instruction
	// offset was ever meant to be on them. This is the only place that fact is
	// reported at all, which is why it is an anomaly rather than a summary
	// clause - see ProjectionStats.PCLabelsSuppressed.
	if proj.PCLabelsSuppressed > 0 {
		add("%s projected without gpu_pc — this profile reached its ceiling of %d distinct "+
			"instruction offsets, so those samples keep their stall reason and source line but "+
			"carry no offset; the workload is loading far more distinct hot code than the "+
			"cardinality budget expects, or ProjectionConfig.MaxDistinctPCLabels is set too low",
			plural(proj.PCLabelsSuppressed, "PC sample", "PC samples"), proj.PCLabelCap)
	}

	for _, k := range []struct {
		one, many string
		stats     EventKindStats
	}{
		{"launch", "launches", snap.SinkStats.Launches},
		{"execution", "executions", snap.SinkStats.Execs},
		{"PC sample", "PC samples", snap.SinkStats.PCSamples},
		{"module", "modules", snap.SinkStats.Modules},
		{"timeline event", "timeline events", snap.SinkStats.Events},
	} {
		lost := k.stats.DroppedFull + k.stats.DroppedInvalid + k.stats.DroppedDownstream
		if lost == 0 {
			continue
		}
		add("sink dropped %s at admission (%d full, %d invalid, %d downstream) — they never "+
			"reached the timeline, so no join counter above accounts for them",
			plural(lost, k.one, k.many), k.stats.DroppedFull, k.stats.DroppedInvalid,
			k.stats.DroppedDownstream)
	}

	return out
}
