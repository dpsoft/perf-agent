package proctree

import (
	"cmp"
	"container/list"
	"maps"
	"slices"
	"time"
)

// Member is one followed generation as subscribers see it.
type Member struct {
	Gen
	Creator uint32
	ExecRev uint32
	Comm    string
}

// Signal names the side work a subscriber does, for failure accounting.
type Signal string

const (
	SignalCFI      Signal = "cfi"
	SignalInterp   Signal = "interp"
	SignalGPUEager Signal = "gpu_eager"
	SignalLabels   Signal = "labels"
)

// Subscriber receives membership changes in order, from one goroutine.
// Operations are idempotent per generation.
type Subscriber interface {
	Added(m Member) error
	Exec(m Member) error
	Removed(g Gen) error
	Signal() Signal
}

// Ring event kinds, as proctree.bpf.c emits them.
const (
	evFork     = 1
	evExec     = 2
	evExit     = 3
	evOverflow = 4
)

type event struct {
	kind             uint32
	gen              Gen
	creator, execRev uint32
	comm             string
}

// OverflowEntry names one process the kernel set could not hold.
type OverflowEntry struct {
	TGID uint32
	Comm string
}

type mirrorCounters struct {
	Total, Peak, Live      int // generations ever admitted; largest and current live population
	RepairAdded            uint64
	RepairRemoved          uint64
	ExecRepaired           uint64
	PIDReused              uint64
	StaleIgnored           uint64
	TombstoneEvictedEarly  uint64
	TombstonePeak          int
	TombstoneDroppedFrozen uint64
	ConfirmErrors          uint64
	Overflow               []OverflowEntry
	OverflowProcesses      uint64
	OverflowSaturated      bool
	Failures               map[Signal]uint64
}

const (
	tombstoneTTL       = 5 * time.Second
	tombstoneCap       = 4096
	tombstoneFrozenCap = 65536
	retiredHistoryCap  = 4096
	overflowDedupCap   = 4096
	overflowListCap    = 64
)

type tombstone struct {
	gen Gen
	at  time.Time
}

// mirror is userspace's view of the kernel membership, keyed by generation.
// The kernel map is authoritative; the mirror turns its changes into ordered
// subscriber callbacks. The current generation of a TGID is the newest one
// the mirror has seen: an older generation's late events are stale, and an
// older generation still present in the map is pending until confirmed gone.
// Whether a PID is followed right now is not the mirror's question; the
// tracker answers it from the kernel.
//
// After freeze the mirror keeps its membership and counters accurate but
// delivers nothing and tears nothing down.
type mirror struct {
	now  func() time.Time
	ttl  time.Duration
	subs []Subscriber

	members map[Gen]*Member
	current map[uint32]Gen // newest generation seen per TGID

	tombs     *list.List // of tombstone, oldest first
	tombByGen map[Gen]*list.Element
	tombByPID map[uint32]*list.Element

	retired     []Gen // ring of the last retiredHistoryCap generations
	retiredNext int
	retiredSet  map[Gen]struct{}
	retiredPID  map[uint32]int // TGID -> number of generations in the ring

	overflowSeen map[Gen]struct{}

	// delivered holds the generations whose Added reached the current
	// subscribers. Exec and Removed go only to those, so a subscriber never
	// hears of a generation it was not told about.
	delivered map[Gen]struct{}

	frozen bool
	c      mirrorCounters

	// comms is each followed TGID's last known name, kept after the member
	// is gone (bounded by maxComms); commChanged queues updates for publish.
	comms       map[uint32]string
	commChanged []uint32
	// commOf reads a live process's name, for members added without an
	// event that carries it (reconciliation, the bootstrap). Nil reads none.
	commOf func(tgid uint32) string
}

func newMirror(now func() time.Time, subs []Subscriber) *mirror {
	return &mirror{
		now:          now,
		ttl:          tombstoneTTL,
		subs:         subs,
		members:      make(map[Gen]*Member),
		current:      make(map[uint32]Gen),
		tombs:        list.New(),
		tombByGen:    make(map[Gen]*list.Element),
		tombByPID:    make(map[uint32]*list.Element),
		retiredSet:   make(map[Gen]struct{}),
		retiredPID:   make(map[uint32]int),
		overflowSeen: make(map[Gen]struct{}),
		delivered:    make(map[Gen]struct{}),
		c:            mirrorCounters{Failures: make(map[Signal]uint64)},
	}
}

func (m *mirror) isCurrent(g Gen) bool {
	cur, ok := m.current[g.TGID]
	return ok && cur == g
}

// seenNotNewer reports whether g is not newer than the TGID's current
// generation. current is a per-TGID high-water mark that outlives the
// bounded retired history, so a generation that was current and has since
// retired stays rejected after the history forgets it.
func (m *mirror) seenNotNewer(g Gen) bool {
	cur, ok := m.current[g.TGID]
	return ok && g.StartNS <= cur.StartNS
}

// maxComms bounds the names kept for processes that may have exited.
const maxComms = 65536

// noteComm records tgid's latest name, for samples collected after the
// process is gone. Changes queue for the next publish.
func (m *mirror) noteComm(tgid uint32, comm string) {
	if comm == "" {
		return
	}
	if m.comms == nil {
		m.comms = map[uint32]string{}
	}
	if old, ok := m.comms[tgid]; ok && old == comm {
		return
	} else if !ok && len(m.comms) >= maxComms {
		return
	}
	m.comms[tgid] = comm
	m.commChanged = append(m.commChanged, tgid)
}

// takeCommChanges returns the names changed since the last call.
func (m *mirror) takeCommChanges() map[uint32]string {
	if len(m.commChanged) == 0 {
		return nil
	}
	out := make(map[uint32]string, len(m.commChanged))
	for _, tgid := range m.commChanged {
		out[tgid] = m.comms[tgid]
	}
	m.commChanged = m.commChanged[:0]
	return out
}

func (m *mirror) apply(ev event) {
	switch ev.kind {
	case evFork:
		m.add(Member{Gen: ev.gen, Creator: ev.creator, ExecRev: ev.execRev, Comm: ev.comm})
	case evExec:
		mem := m.members[ev.gen]
		if mem == nil || !m.isCurrent(ev.gen) || ev.execRev <= mem.ExecRev {
			m.c.StaleIgnored++
			return
		}
		mem.ExecRev = ev.execRev
		if ev.comm != "" {
			mem.Comm = ev.comm
			m.noteComm(ev.gen.TGID, ev.comm)
		}
		m.deliverExec(*mem)
	case evExit:
		if m.members[ev.gen] == nil || !m.isCurrent(ev.gen) {
			m.c.StaleIgnored++
			return
		}
		m.retire(ev.gen)
	case evOverflow:
		m.overflow(ev.gen, ev.comm)
	}
}

// add makes mem a member unless it is stale: older than the TGID's current
// generation, already retired, or already a member.
func (m *mirror) add(mem Member) bool {
	g := mem.Gen
	if _, ok := m.members[g]; ok {
		return false
	}
	if _, retired := m.retiredSet[g]; retired || m.seenNotNewer(g) {
		m.c.StaleIgnored++
		return false
	}
	m.noteComm(g.TGID, mem.Comm)
	if e, ok := m.tombByPID[g.TGID]; ok && e.Value.(tombstone).gen != g {
		// A new lifetime over a retained tombstone: the owner transition
		// releases the old state, so the tombstone is cancelled, not torn
		// down, and its Removed will never be sent.
		delete(m.delivered, e.Value.(tombstone).gen)
		m.dropTomb(e)
		m.c.PIDReused++
	} else if m.retiredPID[g.TGID] > 0 {
		m.c.PIDReused++
	}
	stored := mem
	m.members[g] = &stored
	m.current[g.TGID] = g
	m.c.Total++
	m.c.Peak = max(m.c.Peak, len(m.members))
	m.deliverAdded(stored)
	return true
}

func (m *mirror) retire(g Gen) {
	delete(m.members, g)
	m.remember(g)
	e := m.tombs.PushBack(tombstone{gen: g, at: m.now()})
	m.tombByGen[g] = e
	if m.isCurrent(g) {
		m.tombByPID[g.TGID] = e
	}
	m.c.TombstonePeak = max(m.c.TombstonePeak, m.tombs.Len())
	if m.frozen {
		if m.tombs.Len() > tombstoneFrozenCap {
			front := m.tombs.Front()
			delete(m.delivered, front.Value.(tombstone).gen) // never delivered now
			m.dropTomb(front)
			m.c.TombstoneDroppedFrozen++
		}
		return
	}
	if m.tombs.Len() > tombstoneCap {
		oldest := m.tombs.Front()
		m.dropTomb(oldest)
		m.c.TombstoneEvictedEarly++
		m.deliverRemoved(oldest.Value.(tombstone).gen)
	}
}

func (m *mirror) dropTomb(e *list.Element) {
	t := e.Value.(tombstone)
	m.tombs.Remove(e)
	delete(m.tombByGen, t.gen)
	if m.tombByPID[t.gen.TGID] == e {
		delete(m.tombByPID, t.gen.TGID)
	}
}

func (m *mirror) remember(g Gen) {
	if len(m.retired) < retiredHistoryCap {
		m.retired = append(m.retired, g)
	} else {
		old := m.retired[m.retiredNext]
		delete(m.retiredSet, old)
		if m.retiredPID[old.TGID]--; m.retiredPID[old.TGID] <= 0 {
			delete(m.retiredPID, old.TGID)
		}
		m.retired[m.retiredNext] = g
		m.retiredNext = (m.retiredNext + 1) % retiredHistoryCap
	}
	m.retiredSet[g] = struct{}{}
	m.retiredPID[g.TGID]++
}

// expire tears down tombstones older than the TTL, oldest first. Each leaves
// the list before its teardown runs, so a slow subscriber cannot see one
// twice.
func (m *mirror) expire(now time.Time) {
	if m.frozen {
		return
	}
	var due []Gen
	for e := m.tombs.Front(); e != nil; {
		t := e.Value.(tombstone)
		if now.Sub(t.at) < m.ttl {
			break
		}
		next := e.Next()
		m.dropTomb(e)
		due = append(due, t.gen)
		e = next
	}
	for _, g := range due {
		m.deliverRemoved(g)
	}
}

// reconcile diffs the kernel snapshot against the mirror. It adds the newest
// generation per TGID that the mirror is missing, repairs a lost exec by
// revision, and retires a member the snapshot no longer holds, or an older
// pending generation, only once confirmGone confirms it. A failed
// confirmation retires nothing.
func (m *mirror) reconcile(live map[Gen]proctreeFollowedVal, confirmGone func(Gen) (bool, error)) {
	newest := make(map[uint32]Gen)
	for g := range live {
		if cur, ok := newest[g.TGID]; !ok || g.StartNS > cur.StartNS {
			newest[g.TGID] = g
		}
	}
	gens := make([]Gen, 0, len(newest))
	for _, g := range newest {
		gens = append(gens, g)
	}
	slices.SortFunc(gens, func(a, b Gen) int { return cmp.Compare(a.TGID, b.TGID) })
	for _, g := range gens {
		v := live[g]
		if _, ok := m.members[g]; ok {
			continue
		}
		var comm string
		if m.commOf != nil {
			comm = m.commOf(g.TGID)
		}
		if m.add(Member{Gen: g, Creator: v.CreatorTgid, ExecRev: v.ExecRev, Comm: comm}) {
			m.c.RepairAdded++
		}
	}

	members := make([]Gen, 0, len(m.members))
	for g := range m.members {
		members = append(members, g)
	}
	slices.SortFunc(members, func(a, b Gen) int {
		return cmp.Or(cmp.Compare(a.TGID, b.TGID), cmp.Compare(a.StartNS, b.StartNS))
	})
	for _, g := range members {
		mem := m.members[g]
		v, present := live[g]
		if present && m.isCurrent(g) {
			if v.ExecRev > mem.ExecRev {
				mem.ExecRev = v.ExecRev
				m.c.ExecRepaired++
				m.deliverExec(*mem)
			}
			continue
		}
		isGone, err := confirmGone(g)
		if err != nil {
			m.c.ConfirmErrors++
			continue
		}
		if isGone {
			m.retire(g)
			m.c.RepairRemoved++
		}
	}
}

func (m *mirror) overflow(g Gen, comm string) {
	if _, ok := m.overflowSeen[g]; ok {
		return
	}
	if len(m.overflowSeen) >= overflowDedupCap {
		m.c.OverflowSaturated = true
		return
	}
	m.overflowSeen[g] = struct{}{}
	m.c.OverflowProcesses++
	if len(m.c.Overflow) < overflowListCap {
		m.c.Overflow = append(m.c.Overflow, OverflowEntry{TGID: g.TGID, Comm: comm})
	}
}

func (m *mirror) freeze() { m.frozen = true }

// currentMembers returns the current generation of every TGID that has one,
// ordered by TGID.
func (m *mirror) currentMembers() []Member {
	out := make([]Member, 0, len(m.members))
	for g, mem := range m.members {
		if m.isCurrent(g) {
			out = append(out, *mem)
		}
	}
	slices.SortFunc(out, func(a, b Member) int { return cmp.Compare(a.TGID, b.TGID) })
	return out
}

// attach installs the subscribers and replays the current members to them.
// The delivery record restarts with the replay: generations that retired or
// were pending before it are never Exec'd or Removed to these subscribers,
// while their tombstones still count and retain as before.
func (m *mirror) attach(subs []Subscriber) {
	clear(m.delivered)
	m.subs = subs
	if !m.frozen {
		m.replayAdded()
	}
}

// replayAdded delivers Added for every current member, in TGID order. A
// subscriber that attaches after the mirror was seeded starts from it.
func (m *mirror) replayAdded() {
	for _, mem := range m.currentMembers() {
		m.deliverAdded(mem)
	}
}

func (m *mirror) tombstoneLen() int { return m.tombs.Len() }

func (m *mirror) counters() mirrorCounters {
	c := m.c
	c.Live = len(m.members)
	c.Overflow = slices.Clone(m.c.Overflow)
	c.Failures = maps.Clone(m.c.Failures)
	return c
}

func (m *mirror) deliverAdded(mem Member) {
	if m.frozen {
		return
	}
	m.delivered[mem.Gen] = struct{}{}
	for _, s := range m.subs {
		if err := s.Added(mem); err != nil {
			m.c.Failures[s.Signal()]++
		}
	}
}

func (m *mirror) deliverExec(mem Member) {
	if _, ok := m.delivered[mem.Gen]; m.frozen || !ok {
		return
	}
	for _, s := range m.subs {
		if err := s.Exec(mem); err != nil {
			m.c.Failures[s.Signal()]++
		}
	}
}

func (m *mirror) deliverRemoved(g Gen) {
	if _, ok := m.delivered[g]; m.frozen || !ok {
		return
	}
	delete(m.delivered, g)
	for _, s := range m.subs {
		if err := s.Removed(g); err != nil {
			m.c.Failures[s.Signal()]++
		}
	}
}
