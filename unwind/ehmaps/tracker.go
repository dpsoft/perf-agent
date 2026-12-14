package ehmaps

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/cilium/ebpf"
)

// PIDTracker holds per-PID state for the hybrid unwinder. Each Attach
// populates pid_mappings for that PID and takes a TableStore reference
// for every unique binary in the process's address space. Detach
// reverses both.
//
// Attach is called once per binary in the target's address space.
// Subsequent calls for the same PID with a different binPath append
// to the pid_mappings array. The integration test exercises
// the full flow via MmapWatcher events driving Attach automatically.
type PIDTracker struct {
	store       *TableStore
	pidMappings *ebpf.Map
	pidMapLens  *ebpf.Map

	mu        sync.Mutex
	perPID    map[uint32]*pidState
	seen      map[uint32]map[string]struct{} // pid → binaries already attached; guarded by mu
	rev       map[uint32]uint64              // pid → mapping revision, bumped by every commit and detach; guarded by mu
	onNewExec func(pid uint32)               // nil → no hook; producer skips dispatch entirely

	fence           OwnerFence // non-nil: follow mode owns PID lifecycles
	poisonedCommits uint64
	leakedLeases    uint64
	leaked          []leakedState // kept by a Detach whose deletes failed; released by Close
}

type pidState struct {
	mappings []PIDMapping
	tableIDs map[uint64]struct{}            // legacy references, held through the PID's holder
	leases   map[Holder]map[uint64]struct{} // lease → tables, from installed preparations
	poisoned bool                           // a commit's rollback failed; the entries were deleted
}

func newPIDState() *pidState {
	return &pidState{tableIDs: map[uint64]struct{}{}, leases: map[Holder]map[uint64]struct{}{}}
}

type leakedState struct {
	pid uint32
	st  *pidState
}

// NewPIDTracker wires a tracker around an already-loaded set of BPF maps.
// Caller owns the maps; the tracker does not close them.
func NewPIDTracker(store *TableStore, pidMappings, pidMapLengths *ebpf.Map) *PIDTracker {
	return &PIDTracker{
		store:       store,
		pidMappings: pidMappings,
		pidMapLens:  pidMapLengths,
		perPID:      map[uint32]*pidState{},
		seen:        map[uint32]map[string]struct{}{},
		rev:         map[uint32]uint64{},
	}
}

// SetOnNewExec registers a hook that Run calls when it observes a new
// group-leader fork (PERF_RECORD_FORK with pid == tid), which the kernel
// emits for every new process created via fork/exec. Pass nil to clear the
// hook. Must be called before Run to avoid races.
//
// The hook runs synchronously on Run's goroutine. When no hook is registered
// (the default), Run performs a single nil check and skips dispatch entirely,
// so an unused hook costs one branch per exec.
func (t *PIDTracker) SetOnNewExec(fn func(pid uint32)) {
	t.onNewExec = fn
}

// Attach walks /proc/<pid>/maps for binPath, acquires CFI via the store,
// and installs a pid_mappings row. Safe to call multiple times with
// different binPaths for the same PID — mappings accumulate.
//
// binPath is the cache key (the symbolic path; stable across PIDs).
// openPath is the file actually opened to read the build-id and compile
// CFI; pass "" to use binPath. openPath differs only when the symbolic
// path is unreachable from the agent's namespace (deleted-but-mapped
// binary, sidecar / mount-namespace cases) and the caller routed I/O
// through /proc/<pid>/map_files. The pid_mappings table itself does
// not need either path — it only stores va ranges keyed by tableID.
func (t *PIDTracker) Attach(pid uint32, binPath, openPath string) error {
	// A tracker with no TableStore cannot attach anything, and this is where
	// that becomes visible rather than fatal. Run reaches here from its own
	// goroutine, via AttachAllMappings, so a nil dereference takes the whole
	// process down instead of failing one mapping -- which is what happened
	// in #191: a test built a tracker with a nil store because it only wanted
	// the OnNewExec hook, and the panic surfaced only on a machine where the
	// synthetic pid it used happened to exist.
	//
	// Returned rather than refused in NewPIDTracker: two tests legitimately
	// construct a store-less tracker to exercise Run's hook and observer
	// dispatch, which touch no table at all.
	if t.store == nil {
		return fmt.Errorf("attach %s pid=%d: tracker has no table store", binPath, pid)
	}
	if openPath == "" {
		openPath = binPath
	}
	tableID, _, err := t.store.AcquireBinary(binPath, openPath, pid)
	if err != nil {
		return fmt.Errorf("acquire %s: %w", binPath, err)
	}
	newMappings, err := LoadProcessMappings(int(pid), binPath, openPath, tableID)
	if err != nil {
		_ = t.store.ReleaseBinary(tableID, pid)
		return fmt.Errorf("load mappings pid=%d: %w", pid, err)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.perPID[pid]
	if !ok {
		st = newPIDState()
		t.perPID[pid] = st
	}
	st.mappings = append(st.mappings, newMappings...)
	st.tableIDs[tableID] = struct{}{}
	return PopulatePIDMappings(PopulatePIDMappingsArgs{
		PID: pid, Mappings: st.mappings,
		OuterMap: t.pidMappings, LengthMap: t.pidMapLens,
	})
}

// EnrollWithoutCompile populates pid_mappings for binPath under pid
// WITHOUT compiling CFI. Used by the lazy mode (Option A2) to give the
// walker enough mapping info to classify per-frame, deferring the
// expensive ehcompile.Compile call to the first sample miss.
//
// binPath is the cache key (symbolic path; also the key used in
// buildIDCache so two PIDs mapping the same binary share one build-id
// read). openPath is the file actually opened to read the build-id and
// match against /proc/<pid>/maps; pass "" to use binPath. They differ
// only when the symbolic path is unreachable from the agent's namespace.
//
// buildIDCache is shared across calls so each unique binary's build-id
// is read exactly once across all PIDs. Caller owns the cache.
//
// Does NOT increment the TableStore refcount — compile-time refcounting
// is handled by AttachCompileOnly when the drainer compiles on demand.
func (t *PIDTracker) EnrollWithoutCompile(pid uint32, binPath, openPath string, buildIDCache map[string][]byte) error {
	if openPath == "" {
		openPath = binPath
	}
	buildID, ok := buildIDCache[binPath]
	if !ok {
		var err error
		buildID, err = ReadBuildID(openPath)
		if err != nil {
			return fmt.Errorf("build-id %s: %w", binPath, err)
		}
		buildIDCache[binPath] = buildID
	}
	tableID := TableIDForBuildID(buildID)

	newMappings, err := LoadProcessMappings(int(pid), binPath, openPath, tableID)
	if err != nil {
		return fmt.Errorf("load mappings pid=%d: %w", pid, err)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	st, exists := t.perPID[pid]
	if !exists {
		st = newPIDState()
		t.perPID[pid] = st
	}
	st.mappings = append(st.mappings, newMappings...)
	// NOTE: do NOT add tableID to st.tableIDs — no refcount taken.
	// AttachCompileOnly will record it when the drainer compiles on demand.
	return PopulatePIDMappings(PopulatePIDMappingsArgs{
		PID: pid, Mappings: st.mappings,
		OuterMap: t.pidMappings, LengthMap: t.pidMapLens,
	})
}

// AttachCompileOnly compiles CFI for binPath and registers the tableID
// for refcount-tracked release. Assumes pid_mappings already has an
// entry for this binary (set by a prior EnrollWithoutCompile). Used by
// the lazy CFI miss drainer.
//
// binPath is the cache key (symbolic path). openPath is the file actually
// opened for ehcompile; pass "" to use binPath. See Attach for the
// rationale.
//
// Skips LoadProcessMappings + PopulatePIDMappings — the enrolled state
// already covers them. Calling this for a binary that was NOT enrolled
// would leave pid_mappings empty for it; the walker would still hit
// MAPPING_NOT_FOUND and fall through to FP-only.
func (t *PIDTracker) AttachCompileOnly(pid uint32, binPath, openPath string) error {
	if openPath == "" {
		openPath = binPath
	}
	tableID, _, err := t.store.AcquireBinary(binPath, openPath, pid)
	if err != nil {
		return fmt.Errorf("acquire %s: %w", binPath, err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.perPID[pid]
	if !ok {
		st = newPIDState()
		t.perPID[pid] = st
	}
	st.tableIDs[tableID] = struct{}{}
	return nil
}

// Detach removes the PID from the pid_mappings map and releases every
// reference it held: legacy PID references and leases, poisoned ones
// included. The references are released only after both deletes succeed;
// if a delete fails, rows referencing them may still be visible, so they are
// kept, counted as leaked, and released by Close. Safe to call for an
// unknown PID (no-op).
func (t *PIDTracker) Detach(pid uint32) error {
	t.mu.Lock()
	delete(t.seen, pid) // even with no state: a failed attach still marked its binary seen
	t.rev[pid]++        // a snapshot taken before this detach is stale
	st, ok := t.perPID[pid]
	if !ok {
		t.mu.Unlock()
		return nil
	}
	delete(t.perPID, pid)
	t.mu.Unlock()

	var delErr error
	if t.pidMappings != nil {
		if err := t.pidMappings.Delete(pid); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			delErr = fmt.Errorf("delete pid_mappings[%d]: %w", pid, err)
		}
	}
	if t.pidMapLens != nil {
		if err := t.pidMapLens.Delete(pid); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			delErr = errors.Join(delErr, fmt.Errorf("delete pid_mapping_lengths[%d]: %w", pid, err))
		}
	}
	if delErr != nil {
		t.mu.Lock()
		t.leaked = append(t.leaked, leakedState{pid: pid, st: st})
		t.leakedLeases += uint64(len(st.leases) + len(st.tableIDs))
		t.mu.Unlock()
		return delErr
	}
	return t.releaseState(pid, st)
}

// mmapEventSource is the shape both *MmapWatcher and
// *MultiCPUMmapWatcher satisfy — Events() returns a read-only channel
// of event records.
type mmapEventSource interface {
	Events() <-chan MmapEventRecord
}

// Run blocks consuming events from the watcher until ctx is canceled or
// the watcher's event channel closes. Call from a goroutine. On MmapEvent
// with an executable filename, auto-attaches the PID if we haven't seen
// that (pid, path) already. On ExitEvent (group-leader only), detaches.
//
// Observers (if any) run BEFORE the tracker's own dispatch for each
// event — they see every event including those the tracker itself
// would filter out. Used by dwarfagent.session to keep a procmap
// Resolver's cache in sync with MMAP2/EXIT events.
func (t *PIDTracker) Run(ctx context.Context, w mmapEventSource, observers ...func(MmapEventRecord)) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-w.Events():
			if !ok {
				return
			}
			if t.fence != nil && !t.fence.Admit(ev.PID) {
				continue // not followed: no observer, no side work
			}
			for _, obs := range observers {
				obs(ev)
			}
			if t.fence != nil {
				// Follow mode: proctree owns fork and exit; an executable
				// mapping is built under the current owner's epoch.
				if ev.Kind == MmapEvent && looksExecutable(ev) {
					t.handleFencedMmap(ev)
				}
				continue
			}
			switch ev.Kind {
			case MmapEvent:
				if !looksExecutable(ev) {
					continue
				}
				t.mu.Lock()
				_, already := t.seen[ev.PID][ev.Filename]
				if !already {
					t.markSeen(ev.PID, []string{ev.Filename})
				}
				t.mu.Unlock()
				if already {
					continue
				}
				// Resolve an openable path: prefer /proc/<pid>/map_files/<va>-<va>
				// (works for deleted-but-mapped binaries) then the symbolic
				// filename. Cache key stays the symbolic Filename.
				openPath := openableBinary(ev.PID, ev.Addr, ev.Addr+ev.Len, ev.Filename)
				if openPath == "" {
					slog.Debug("ehmaps: Attach skipped (no openable path)", "pid", ev.PID, "path", ev.Filename)
					continue
				}
				if err := t.Attach(ev.PID, ev.Filename, openPath); err != nil {
					slog.Debug("ehmaps: Attach failed", "pid", ev.PID, "path", ev.Filename, "err", err)
				}
			case ForkEvent:
				// Only act on group-leader fork (whole new process).
				// Per-thread FORKs fire for every clone inside an
				// existing tracked TGID — no-op those.
				if ev.TID != ev.PID {
					continue
				}
				n, err := AttachAllMappings(t, ev.PID)
				if err != nil || n == 0 {
					slog.Debug("ehmaps: fork Attach failed", "pid", ev.PID, "err", err)
				}
				// Notify the late-activation hook (e.g. Python injector)
				// that a new process was born. Single nil check — no work
				// when no subscriber is registered.
				if t.onNewExec != nil {
					t.onNewExec(ev.PID)
				}
			case ExitEvent:
				// Only act on group-leader exit (whole process gone).
				// Per-thread exits still fire PERF_RECORD_EXIT but leave
				// the process alive; detaching on those would break
				// tracking mid-process.
				if ev.TID != ev.PID {
					continue
				}
				if err := t.Detach(ev.PID); err != nil {
					slog.Debug("ehmaps: Detach failed", "pid", ev.PID, "err", err)
				}
			}
		}
	}
}

// AttachAllMappings walks /proc/<pid>/maps, finds every file-backed
// executable mapping, and calls tracker.Attach once per unique binary
// path. Returns the count of distinct binaries attached.
//
// Call this once at agent startup to cover the main binary plus every
// shared library present at that moment. Subsequent mmaps (dlopen,
// runtime-loaded plugins) are handled by MmapWatcher driving
// PIDTracker.Run.
//
// Attach failures for individual binaries are logged at Debug and
// skipped rather than fatal — a process may have exotic mappings
// (ehcompile-rejectable formats, ELFs without .eh_frame) that we
// shouldn't fail the whole attach on. The first failure is returned
// only if NO binary was successfully attached; otherwise we report
// whatever we managed.
func AttachAllMappings(t *PIDTracker, pid uint32) (int, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return 0, fmt.Errorf("read /proc/%d/maps: %w", pid, err)
	}
	seen := map[string]struct{}{}
	var firstErr error
	n := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		if !strings.Contains(fields[1], "x") {
			continue
		}
		path := fields[5]
		if path == "" || strings.HasPrefix(path, "[") || strings.HasPrefix(path, "//anon") {
			continue
		}
		// Parse the va range so we can fall back to /proc/<pid>/map_files
		// when the symbolic path is unreachable (deleted-but-mapped binary,
		// sidecar / mount-namespace case).
		dash := strings.IndexByte(fields[0], '-')
		if dash < 0 {
			continue
		}
		start, perr := strconv.ParseUint(fields[0][:dash], 16, 64)
		if perr != nil {
			continue
		}
		limit, perr := strconv.ParseUint(fields[0][dash+1:], 16, 64)
		if perr != nil {
			continue
		}
		// Cache-key dedup uses the symbolic path so multiple executable
		// segments of the same binary don't get attached twice.
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		openPath := openableBinary(pid, start, limit, path)
		if openPath == "" {
			continue
		}
		info, err := os.Stat(openPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := t.Attach(pid, path, openPath); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("attach %s: %w", path, err)
			} else {
				slog.Debug("ehmaps: AttachAllMappings: skip", "path", path, "err", err)
			}
			continue
		}
		n++
	}
	if n == 0 && firstErr != nil {
		return 0, firstErr
	}
	return n, nil
}

// AttachAllProcesses walks /proc/* and calls AttachAllMappings for every
// numeric PID directory that still has a live /proc/<pid>/maps.
// Returns (pidCount, distinctBinaryCount, err). The distinct-binary
// count comes from observing the TableStore's CFIRules outer map before
// and after the scan; the walker tolerates individual PID failures
// (process vanished between listdir and open).
//
// Intended for system-wide startup. After this returns, follow-up
// tracking relies on per-CPU MmapWatchers + FORK events.
func AttachAllProcesses(t *PIDTracker) (pids, tables int, err error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, 0, fmt.Errorf("read /proc: %w", err)
	}
	beforeCFI := countCFIRules(t.store)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil {
			continue
		}
		if pid == 0 {
			continue
		}
		// Skip self so the agent doesn't track itself — it has no
		// actionable samples from its own code in practice.
		if int(pid) == os.Getpid() {
			continue
		}
		n, err := AttachAllMappings(t, uint32(pid))
		if err != nil || n == 0 {
			slog.Debug("ehmaps: AttachAllProcesses: skip", "pid", pid, "err", err)
			continue
		}
		pids++
	}
	afterCFI := countCFIRules(t.store)
	return pids, afterCFI - beforeCFI, nil
}

// countCFIRules returns the number of distinct table_ids currently
// present in the TableStore's CFIRules outer map.
func countCFIRules(s *TableStore) int {
	if s == nil || s.CFIRules == nil {
		return 0
	}
	it := s.CFIRules.Iterate()
	var k uint64
	var v uint32
	n := 0
	for it.Next(&k, &v) {
		n++
	}
	return n
}

// looksExecutable filters MMAP2 events down to those worth attaching to.
// Must be an executable mapping (PROT_EXEC), have a real filename
// (non-empty, not an anonymous or special kernel path), and the binary
// must be reachable through either the symbolic path or
// /proc/<pid>/map_files (the latter covers deleted-but-mapped binaries
// and sidecar / mount-namespace cases).
func looksExecutable(ev MmapEventRecord) bool {
	const protExec = 0x4
	if ev.Prot&protExec == 0 {
		return false
	}
	if ev.Filename == "" {
		return false
	}
	if strings.HasPrefix(ev.Filename, "[") || strings.HasPrefix(ev.Filename, "//anon") {
		return false
	}
	// Accept the mapping when either the symbolic path is a regular file
	// or /proc/<pid>/map_files resolves. openableBinary handles both probes.
	if openableBinary(ev.PID, ev.Addr, ev.Addr+ev.Len, filepath.Clean(ev.Filename)) == "" {
		return false
	}
	return true
}
