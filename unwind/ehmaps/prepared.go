package ehmaps

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ErrPartialCommit reports a mapping commit whose rollback failed: the PID's
// entries were deleted, so its walks fall back to frame pointers, and every
// table either state may reference is kept until Detach.
var ErrPartialCommit = errors.New("ehmaps: pid mappings partially committed; entries removed")

// ErrSuperseded refuses a full install whose /proc snapshot predates a
// commit made since for the same PID (an mmap append in the same epoch):
// replacing would drop that commit's rows. Nothing was touched; release the
// preparation and build again.
var ErrSuperseded = errors.New("ehmaps: pid mappings changed since this preparation was taken")

type preparedState uint8

const (
	preparedOpen preparedState = iota
	preparedInstalled
	preparedReleased
)

// Prepared is a PID's mappings built off-lock under a fresh lease, with
// nothing PID-keyed written yet. Install publishes it; Release gives its
// lease back if it was never installed.
type Prepared struct {
	t        *PIDTracker
	pid      uint32
	lease    Holder
	mappings []PIDMapping
	tableIDs map[uint64]struct{}
	paths    []string
	state    preparedState
	baseRev  uint64 // the PID's mapping revision when the snapshot was read
	snapshot bool   // PrepareAll: the whole address space as of baseRev
}

// PrepareOne builds the mappings of one binary of pid under a new lease.
func (t *PIDTracker) PrepareOne(pid uint32, binPath, openPath string) (*Prepared, error) {
	if t.store == nil {
		return nil, fmt.Errorf("prepare %s pid=%d: tracker has no table store", binPath, pid)
	}
	p := t.newPrepared(pid)
	if err := p.add(binPath, openPath); err != nil {
		_ = p.Release()
		return nil, err
	}
	return p, nil
}

// PrepareAll builds the mappings of every executable file mapping of pid
// under one new lease. It fails only if no binary could be prepared.
func (t *PIDTracker) PrepareAll(pid uint32) (*Prepared, error) {
	if t.store == nil {
		return nil, fmt.Errorf("prepare pid=%d: tracker has no table store", pid)
	}
	// The revision is read before the maps: a commit landing after this
	// point makes the snapshot stale and the install refuses it.
	t.mu.Lock()
	rev := t.rev[pid]
	t.mu.Unlock()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return nil, fmt.Errorf("read /proc/%d/maps: %w", pid, err)
	}
	p := t.newPrepared(pid)
	p.snapshot, p.baseRev = true, rev
	seen := map[string]struct{}{}
	var firstErr error
	for line := range strings.SplitSeq(string(data), "\n") {
		path, start, limit, ok := execMapping(line)
		if !ok {
			continue
		}
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		openPath := openableBinary(pid, start, limit, path)
		if openPath == "" {
			continue
		}
		if info, err := os.Stat(openPath); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := p.add(path, openPath); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(p.mappings) == 0 {
		_ = p.Release()
		if firstErr == nil {
			firstErr = fmt.Errorf("prepare pid=%d: no executable mappings", pid)
		}
		return nil, firstErr
	}
	return p, nil
}

// execMapping parses one /proc/<pid>/maps line into an executable,
// file-backed mapping.
func execMapping(line string) (path string, start, limit uint64, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 6 || !strings.Contains(fields[1], "x") {
		return "", 0, 0, false
	}
	path = fields[5]
	if path == "" || strings.HasPrefix(path, "[") || strings.HasPrefix(path, "//anon") {
		return "", 0, 0, false
	}
	lo, hi, found := strings.Cut(fields[0], "-")
	if !found {
		return "", 0, 0, false
	}
	var err error
	if start, err = strconv.ParseUint(lo, 16, 64); err != nil {
		return "", 0, 0, false
	}
	if limit, err = strconv.ParseUint(hi, 16, 64); err != nil {
		return "", 0, 0, false
	}
	return path, start, limit, true
}

func (t *PIDTracker) newPrepared(pid uint32) *Prepared {
	t.mu.Lock()
	rev := t.rev[pid]
	t.mu.Unlock()
	return &Prepared{t: t, pid: pid, lease: t.store.NewLease(), tableIDs: map[uint64]struct{}{}, baseRev: rev}
}

func (p *Prepared) add(binPath, openPath string) error {
	if openPath == "" {
		openPath = binPath
	}
	tableID, _, err := p.t.store.AcquireBinaryAs(binPath, openPath, p.lease)
	if err != nil {
		return fmt.Errorf("acquire %s: %w", binPath, err)
	}
	p.tableIDs[tableID] = struct{}{}
	rows, err := LoadProcessMappings(int(p.pid), binPath, openPath, tableID)
	if err != nil {
		return fmt.Errorf("load mappings pid=%d: %w", p.pid, err)
	}
	p.mappings = append(p.mappings, rows...)
	p.paths = append(p.paths, binPath)
	return nil
}

// Binaries is how many distinct binaries the preparation covers.
func (p *Prepared) Binaries() int { return len(p.paths) }

// Release gives the preparation's lease back. It is idempotent, and a no-op
// once the preparation was installed (the tracker owns the lease then).
func (p *Prepared) Release() error {
	if p == nil || p.state != preparedOpen {
		return nil
	}
	p.state = preparedReleased
	return p.t.releaseLease(p.lease, p.tableIDs)
}

// releaseLease drops one lease's reference to each of its tables.
func (t *PIDTracker) releaseLease(h Holder, tableIDs map[uint64]struct{}) error {
	var errs []error
	for tid := range tableIDs {
		errs = append(errs, t.store.ReleaseBinaryAs(tid, h))
	}
	return errors.Join(errs...)
}

// Install replaces pid's mappings with p's in one staged commit.
//   - Committed: p's state and lease become the PID's, and the old leases
//     are released after the lock.
//   - Rolled back: the old state and leases are untouched; the caller
//     releases p.
//   - Poisoned: the PID keeps both the old leases and p's, because rows
//     referencing either may still be visible; Detach releases them.
func (t *PIDTracker) Install(p *Prepared) error { return t.install(p, false) }

// InstallAppend is Install with the PID's current mappings kept in front
// of p's; on commit, p's lease joins the existing ones.
func (t *PIDTracker) InstallAppend(p *Prepared) error { return t.install(p, true) }

func (t *PIDTracker) install(p *Prepared, appendRows bool) error {
	if p.state != preparedOpen {
		return fmt.Errorf("install pid=%d: preparation is not open", p.pid)
	}
	t.mu.Lock()
	// A whole-process snapshot older than the PID's last commit would drop
	// what that commit added (a same-epoch mmap append). An append keeps the
	// current rows, and a single binary's preparation replaces only what it
	// covers, so only a snapshot is checked.
	if !appendRows && p.snapshot && p.baseRev != t.rev[p.pid] {
		t.mu.Unlock()
		return ErrSuperseded
	}
	old := t.perPID[p.pid]
	rows := p.mappings
	if appendRows && old != nil {
		rows = append(append([]PIDMapping(nil), old.mappings...), p.mappings...)
	}
	res, err := commitPIDMappings(PopulatePIDMappingsArgs{
		PID: p.pid, Mappings: rows, OuterMap: t.pidMappings, LengthMap: t.pidMapLens,
	})
	if res == committed || res == poisoned {
		t.rev[p.pid]++
	}
	switch res {
	case committed:
		var released *pidState
		if appendRows && old != nil {
			old.mappings = rows
			old.leases[p.lease] = p.tableIDs
		} else {
			released = old
			t.perPID[p.pid] = &pidState{
				mappings: rows,
				tableIDs: map[uint64]struct{}{},
				leases:   map[Holder]map[uint64]struct{}{p.lease: p.tableIDs},
			}
			delete(t.seen, p.pid)
		}
		t.markSeen(p.pid, p.paths)
		p.state = preparedInstalled
		t.mu.Unlock()
		if released != nil {
			return t.releaseState(p.pid, released)
		}
		return nil
	case poisoned:
		st := old
		if st == nil {
			st = &pidState{tableIDs: map[uint64]struct{}{}, leases: map[Holder]map[uint64]struct{}{}}
			t.perPID[p.pid] = st
		}
		st.mappings = nil
		st.leases[p.lease] = p.tableIDs
		st.poisoned = true
		// The PID's rows are gone, so none of its binaries is installed
		// any more; a later mmap of one must build again.
		delete(t.seen, p.pid)
		p.state = preparedInstalled
		t.poisonedCommits++
		t.mu.Unlock()
		return fmt.Errorf("%w: %w", ErrPartialCommit, err)
	default:
		t.mu.Unlock()
		return err
	}
}

// releaseState drops every reference a PID's state holds: its legacy PID
// references and every lease, including poisoned ones.
func (t *PIDTracker) releaseState(pid uint32, st *pidState) error {
	if t.store == nil {
		return nil
	}
	var errs []error
	for tid := range st.tableIDs {
		errs = append(errs, t.store.ReleaseBinary(tid, pid))
	}
	for h, tids := range st.leases {
		errs = append(errs, t.releaseLease(h, tids))
	}
	return errors.Join(errs...)
}

func (t *PIDTracker) markSeen(pid uint32, paths []string) {
	bucket := t.seen[pid]
	if bucket == nil {
		bucket = map[string]struct{}{}
		t.seen[pid] = bucket
	}
	for _, p := range paths {
		bucket[p] = struct{}{}
	}
}

// TrackerStats counts the outcomes callers cannot see from a single call.
type TrackerStats struct {
	PoisonedCommits uint64
	LeakedLeases    uint64
}

func (t *PIDTracker) Stats() TrackerStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return TrackerStats{PoisonedCommits: t.poisonedCommits, LeakedLeases: t.leakedLeases}
}

// Close releases the references Detach had to keep because a delete of the
// PID's entries failed. The maps themselves belong to the caller.
func (t *PIDTracker) Close() error {
	t.mu.Lock()
	leaked := t.leaked
	t.leaked = nil
	t.mu.Unlock()
	var errs []error
	for _, l := range leaked {
		errs = append(errs, t.releaseState(l.pid, l.st))
	}
	return errors.Join(errs...)
}

// OwnerFence is the follow-mode owner of PID lifecycles. Run admits only its
// PIDs, leaves fork and exit to it, and publishes an mmap build only under
// the owner epoch that was current when the event was dequeued.
type OwnerFence interface {
	Admit(pid uint32) bool
	Epoch(pid uint32) (uint64, bool)
	Fenced(pid uint32, epoch uint64, fn func() error) (bool, error)
}

// SetExternalLifecycle hands PID lifecycles to f. Must be called before Run.
func (t *PIDTracker) SetExternalLifecycle(f OwnerFence) { t.fence = f }

// handleFencedMmap builds an executable mapping off-lock under the owner
// epoch captured now, and installs it only if that epoch still owns the
// PID. A refused or rolled-back build releases its lease.
func (t *PIDTracker) handleFencedMmap(ev MmapEventRecord) {
	e, ok := t.fence.Epoch(ev.PID)
	if !ok {
		return
	}
	t.mu.Lock()
	_, already := t.seen[ev.PID][ev.Filename]
	t.mu.Unlock()
	if already {
		return
	}
	openPath := openableBinary(ev.PID, ev.Addr, ev.Addr+ev.Len, ev.Filename)
	if openPath == "" {
		openPath = ev.Filename
	}
	p, err := t.PrepareOne(ev.PID, ev.Filename, openPath)
	if err != nil {
		return
	}
	installed, err := t.fence.Fenced(ev.PID, e, func() error { return t.InstallAppend(p) })
	if !installed || err != nil {
		_ = p.Release() // a no-op if the commit was poisoned
	}
}
