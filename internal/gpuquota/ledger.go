package gpuquota

import (
	"cmp"
	"errors"
	"slices"
	"sync"
	"time"
)

// Key names one process lifetime: its thread-group ID and the exact start
// time (boot-time nanoseconds) follow-children keys its generation by. A
// reused PID is a different Key.
type Key struct {
	TGID    uint32
	StartNS uint64
}

// State is a candidate's standing.
type State uint8

const (
	// Granted: 'G' may have reached the worker. Charged until death.
	Granted State = iota + 1
	// RolledBack: the only 'G' write failed with zero bytes accepted. The
	// worker is dormant for life; uncharged.
	RolledBack
	// Denied: 'D' decided. Dormant for life; uncharged.
	Denied
	// Unknown: found running at startup, or a watch or read failure. It may
	// hold a permission from an earlier agent, so it is charged until death.
	Unknown
	// UnknownGranted: unknown, then granted on its first request. The same
	// single charge.
	UnknownGranted
	// UnknownDenied: unknown, then denied on its first request. It keeps its
	// charge, because it may hold an earlier permission.
	UnknownDenied
)

func (s State) String() string {
	switch s {
	case Granted:
		return "granted"
	case RolledBack:
		return "rolled-back"
	case Denied:
		return "denied"
	case Unknown:
		return "unknown"
	case UnknownGranted:
		return "unknown-granted"
	case UnknownDenied:
		return "unknown-denied"
	}
	return "none"
}

func (s State) unknownFamily() bool {
	return s == Unknown || s == UnknownGranted || s == UnknownDenied
}

// Decision is the reply to one grant request. Drop means no reply at all:
// nothing is charged or counted, and the client reads EOF.
type Decision struct {
	Reply  byte // 'G' or 'D'
	Cached bool // a repeat of an earlier decision for the same lifetime
	Drop   bool
}

var (
	replyG = Decision{Reply: 'G'}
	replyD = Decision{Reply: 'D'}
	drop   = Decision{Drop: true}
)

// StepKind is what Begin found.
type StepKind uint8

const (
	// StepFull: a new lifetime while every record slot is taken. 'D'.
	StepFull StepKind = iota + 1
	// StepReserved: a new lifetime; a pending record now holds a slot. Add
	// the watch, then call Attach.
	StepReserved
	// StepNeedsWatch: an unwatched unknown making its first request. Add the
	// watch, then call Attach.
	StepNeedsWatch
	// StepCached: everything else. The step's Decision is the reply; no
	// watch is wanted.
	StepCached
)

// Step is Begin's answer.
type Step struct {
	Kind     StepKind
	Decision Decision
}

// EnrollClass is how the enroll endpoint classifies a client in quota mode.
type EnrollClass uint8

const (
	// EnrollGranted: this agent granted the lifetime.
	EnrollGranted EnrollClass = iota + 1
	// EnrollAdopted: an unknown lifetime proved itself by enrolling.
	EnrollAdopted
	// EnrollNoncompliant: any other followed client. Served, never charged.
	EnrollNoncompliant
)

func (c EnrollClass) String() string {
	switch c {
	case EnrollGranted:
		return "granted"
	case EnrollAdopted:
		return "adopted"
	case EnrollNoncompliant:
		return "noncompliant"
	}
	return "none"
}

// ErrLedgerFull: the ledger has no room for a lifetime it must account for.
var ErrLedgerFull = errors.New("gpuquota: ledger full")

// noncompliantMax bounds the set of noncompliant lifetimes remembered for
// CFI; they are never watched, so without a bound PID churn would grow it.
const noncompliantMax = 4096

type record struct {
	pending     bool // reserved by Begin, not yet a candidate
	pendingDead bool // died while pending; the next Attach drops it

	state        State
	charged      bool
	watched      bool
	mayDelivered bool // 'G' may have reached the worker
	firstWritten bool // the first 'G' write has reported its outcome
	decided      bool // an unknown has had its first request decided
	adopted      bool

	launches    uint64
	firstLaunch time.Time
	validExecs  uint64
	lastValid   time.Time
	zeroTime    uint64 // executions whose start or end timestamp was zero

	// health is the producer's own cumulative report (gpu_health_v1), the
	// largest value seen per counter; enableFailedAt is when it first
	// reported an enable failure.
	health         HealthCounters
	enableFailedAt time.Time
}

// HealthCounters is a granted worker's cumulative CUPTI health, as the
// producer reports it.
type HealthCounters struct {
	EnableFailed uint64
	Enabled      uint64
	Execs        uint64
	ZeroTime     uint64
}

// permitted: this agent granted the lifetime, or it is an unknown that has
// proved itself. Only these get GPU CFI through the ledger and health checks.
func (r *record) permitted() bool {
	return r.state == Granted || (r.state.unknownFamily() && r.adopted)
}

// Ledger is the grant authority's state. Safe for concurrent use.
type Ledger struct {
	mu       sync.Mutex
	limit    Limit
	capacity int

	recs     map[Key]*record
	live     int // candidates (records not pending)
	nCharged int // candidates holding a slot

	noncompliant      map[Key]struct{}
	noncompliantOrder []Key

	stats Report // cumulative counters only
}

// New returns a ledger enforcing limit, holding at most capacity records.
func New(limit Limit, capacity int) *Ledger {
	return &Ledger{
		limit:        limit,
		capacity:     capacity,
		recs:         map[Key]*record{},
		noncompliant: map[Key]struct{}{},
	}
}

// Bootstrap charges a running lifetime as unknown before any grant is
// served. A key already held is left as it is. ErrLedgerFull when there is no
// room: startup must fail rather than drop a required charge.
func (l *Ledger) Bootstrap(k Key, watched bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.recs[k]; ok {
		return nil
	}
	if len(l.recs) >= l.capacity {
		return ErrLedgerFull
	}
	l.recs[k] = &record{state: Unknown, charged: true, watched: watched}
	l.live++
	l.nCharged++
	l.stats.Unknown++
	return nil
}

// MarkWatched records that a watch now covers k.
func (l *Ledger) MarkWatched(k Key) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r, ok := l.recs[k]; ok {
		r.watched = true
	}
}

// Unwatched records that k's watch failed. It stays charged.
func (l *Ledger) Unwatched(k Key) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r, ok := l.recs[k]; ok {
		r.watched = false
	}
}

// WatchFor reports whether a watch on k is wanted now.
func (l *Ledger) WatchFor(k Key) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	return ok && (r.pending || (r.state == Unknown && !r.decided && !r.watched))
}

// Begin starts a request from k. See StepKind for what the caller does next.
func (l *Ledger) Begin(k Key) Step {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	if !ok {
		if len(l.recs) >= l.capacity {
			l.stats.DeniedLedgerFull++
			return Step{Kind: StepFull, Decision: replyD}
		}
		l.recs[k] = &record{pending: true}
		return Step{Kind: StepReserved}
	}
	if r.pending {
		// Another request for k is between Begin and Attach. Serving is
		// serial, so this does not happen; never decide twice if it does.
		return Step{Kind: StepCached, Decision: drop}
	}
	if r.state == Unknown && !r.decided {
		if !r.watched {
			return Step{Kind: StepNeedsWatch}
		}
		return Step{Kind: StepCached, Decision: l.decideUnknownLocked(r)}
	}
	return Step{Kind: StepCached, Decision: cached(r.state)}
}

func cached(s State) Decision {
	switch s {
	case Granted, UnknownGranted:
		return Decision{Reply: 'G', Cached: true}
	default:
		return Decision{Reply: 'D', Cached: true}
	}
}

// Attach completes a StepReserved or StepNeedsWatch request, once the caller
// has tried to add the watch.
func (l *Ledger) Attach(k Key, watched bool) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	if !ok {
		// An existing candidate died between Begin and Attach.
		return drop
	}
	if r.pending {
		if r.pendingDead {
			delete(l.recs, k)
			return drop
		}
		if !watched {
			delete(l.recs, k)
			l.stats.DeniedUnbound++
			return replyD
		}
		r.pending = false
		r.watched = true
		l.live++
		if l.nCharged < l.limit.Target(l.live) {
			r.state = Granted
			r.charged = true
			r.mayDelivered = true
			l.nCharged++
			l.stats.Granted++
			return replyG
		}
		r.state = Denied
		l.stats.Denied++
		return replyD
	}
	if r.state == Unknown && !r.decided {
		if !watched {
			// A 'G' is never written without a watched record.
			r.decided = true
			r.state = UnknownDenied
			l.stats.UnknownDenied++
			return replyD
		}
		r.watched = true
		return l.decideUnknownLocked(r)
	}
	return cached(r.state)
}

// decideUnknownLocked decides an unknown's first request, excluding its own
// charge from the count: it already holds the one charge it would take.
func (l *Ledger) decideUnknownLocked(r *record) Decision {
	r.decided = true
	if l.nCharged-1 < l.limit.Target(l.live) {
		r.state = UnknownGranted
		r.mayDelivered = true
		l.stats.UnknownGranted++
		return replyG
	}
	r.state = UnknownDenied
	l.stats.UnknownDenied++
	return replyD
}

// FirstWrite reports how a 'G' write to k went. Only the first write of a
// Granted lifetime can roll it back, and only when it failed with zero bytes
// accepted; every other outcome makes the grant permanent until death.
func (l *Ledger) FirstWrite(k Key, zeroByteFailure bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	if !ok || r.firstWritten {
		return
	}
	r.firstWritten = true
	if r.state != Granted || !zeroByteFailure {
		return
	}
	r.state = RolledBack
	r.mayDelivered = false
	r.charged = false
	l.nCharged--
	l.stats.RolledBack++
}

// Throttled counts a request refused by admission. It is not a candidate.
func (l *Ledger) Throttled() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stats.DeniedThrottled++
}

// Released records k's confirmed death. Idempotent; a key it does not hold
// is ignored.
func (l *Ledger) Released(k Key) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.noncompliant, k)
	r, ok := l.recs[k]
	if !ok {
		return
	}
	if r.pending {
		r.pendingDead = true
		return
	}
	if r.charged {
		l.nCharged--
	}
	l.live--
	delete(l.recs, k)
	l.stats.ReleasedDead++
}

// Enroll classifies an enroll-endpoint client and records it. Every class is
// served; adoption installs CFI for an unknown without touching its charge,
// and a noncompliant client never becomes a candidate.
func (l *Ledger) Enroll(k Key) EnrollClass {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r, ok := l.recs[k]; ok && !r.pending {
		switch {
		case r.state == Granted:
			return EnrollGranted
		case r.state.unknownFamily():
			l.adoptLocked(r)
			return EnrollAdopted
		}
	}
	l.noteNoncompliantLocked(k)
	return EnrollNoncompliant
}

func (l *Ledger) adoptLocked(r *record) {
	if !r.adopted {
		r.adopted = true
		l.stats.Adopted++
	}
}

func (l *Ledger) noteNoncompliantLocked(k Key) {
	if _, ok := l.noncompliant[k]; ok {
		return
	}
	l.stats.Noncompliant++
	// Evict oldest-first while full. Entries for keys already released are
	// stale: skip them, they free nothing.
	for len(l.noncompliant) >= noncompliantMax && len(l.noncompliantOrder) > 0 {
		old := l.noncompliantOrder[0]
		l.noncompliantOrder = l.noncompliantOrder[1:]
		delete(l.noncompliant, old)
	}
	l.noncompliant[k] = struct{}{}
	l.noncompliantOrder = append(l.noncompliantOrder, k)
	// Released drops keys from the map but not from the order, so churn of
	// short-lived clients would grow it without bound: compact once it holds
	// twice what the map can, keeping only live entries, oldest first.
	if len(l.noncompliantOrder) > 2*noncompliantMax {
		kept := make([]Key, 0, len(l.noncompliant))
		for _, o := range l.noncompliantOrder {
			if _, ok := l.noncompliant[o]; ok {
				kept = append(kept, o)
			}
		}
		l.noncompliantOrder = kept
	}
}

// ValidExec records a valid GPU execution attributed to k. It confirms
// health, and adopts an unknown lifetime.
func (l *Ledger) ValidExec(k Key) {
	l.validExecAt(k, time.Now())
}

func (l *Ledger) validExecAt(k Key, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	if !ok || r.pending {
		return
	}
	r.validExecs++
	r.lastValid = now
	if r.state.unknownFamily() {
		l.adoptLocked(r)
	}
}

// Health records the producer's cumulative health report for k. Counters
// only grow, so an older snapshot arriving late never lowers them.
func (l *Ledger) Health(k Key, h HealthCounters) { l.healthAt(k, h, time.Now()) }

func (l *Ledger) healthAt(k Key, h HealthCounters, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	if !ok || r.pending {
		return
	}
	if h.EnableFailed > 0 && r.health.EnableFailed == 0 {
		r.enableFailedAt = now
	}
	// Only a worker granted in grant mode sends health, and only once its
	// CUPTI has started: as much proof of activation as a valid execution.
	if r.state.unknownFamily() {
		l.adoptLocked(r)
	}
	r.health.EnableFailed = max(r.health.EnableFailed, h.EnableFailed)
	r.health.Enabled = max(r.health.Enabled, h.Enabled)
	r.health.Execs = max(r.health.Execs, h.Execs)
	r.health.ZeroTime = max(r.health.ZeroTime, h.ZeroTime)
}

// ZeroTimeExec records an execution attributed to k whose start or end
// timestamp was zero: produced, but not usable as timing.
func (l *Ledger) ZeroTimeExec(k Key) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r, ok := l.recs[k]; ok && !r.pending {
		r.zeroTime++
	}
}

// Counters are k's observed launches, valid executions and zero-time
// executions; ok is false when the ledger holds no candidate for k.
func (l *Ledger) Counters(k Key) (launches, valid, zeroTime uint64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, found := l.recs[k]
	if !found || r.pending {
		return 0, 0, 0, false
	}
	return r.launches, r.validExecs, r.zeroTime, true
}

// LaunchSeen records a kernel launch attributed to k, for health.
func (l *Ledger) LaunchSeen(k Key) { l.launchSeenAt(k, time.Now()) }

func (l *Ledger) launchSeenAt(k Key, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	if !ok || r.pending {
		return
	}
	if r.launches == 0 {
		r.firstLaunch = now
	}
	r.launches++
}

// CFIAllowed reports whether GPU CFI may be installed for k: a lifetime this
// agent granted, an adopted unknown, or a noncompliant client the enroll
// endpoint served.
func (l *Ledger) CFIAllowed(k Key) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r, ok := l.recs[k]; ok && !r.pending {
		if r.permitted() {
			return true
		}
	}
	_, ok := l.noncompliant[k]
	return ok
}

// Snapshot is the report at now, with health judged against healthT.
func (l *Ledger) Snapshot(now time.Time, healthT time.Duration) Report {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.stats
	r.Mode = l.limit.String()
	r.Live = l.live
	r.Charged = l.nCharged
	r.Target = l.limit.Target(l.live)
	r.Overshoot = max(0, l.nCharged-r.Target)
	r.Exhausted = l.nCharged >= r.Target
	var listed []LifetimeHealth
	for k, rec := range l.recs {
		if rec.pending {
			continue
		}
		if rec.charged && !rec.watched {
			r.UnwatchedCharged++
		}
		if !rec.permitted() {
			continue
		}
		h := rec.healthAt(now, healthT)
		switch h {
		case healthUnhealthy:
			r.Unhealthy++
		case healthNotConfirmed:
			r.NotConfirmed++
		}
		if h != healthConfirmed || rec.health.EnableFailed > 0 {
			listed = append(listed, rec.view(k, h, now))
		}
	}
	slices.SortFunc(listed, func(a, b LifetimeHealth) int {
		return cmp.Or(cmp.Compare(a.TGID, b.TGID), cmp.Compare(a.StartNS, b.StartNS))
	})
	if len(listed) > lifetimesMax {
		r.LifetimesMore = len(listed) - lifetimesMax
		listed = listed[:lifetimesMax]
	}
	r.Lifetimes = listed
	return r
}

// lifetimesMax caps the per-worker lines in the report.
const lifetimesMax = 64

const (
	healthConfirmed    = "confirmed"
	healthNotConfirmed = "not_confirmed"
	healthUnhealthy    = "unhealthy"
)

// healthAt: confirmed once a valid execution was attributed; unhealthy when
// launches were seen, or the producer reported an enable failure, and no
// valid execution followed within healthT; not confirmed otherwise.
func (r *record) healthAt(now time.Time, healthT time.Duration) string {
	switch {
	case r.validExecs > 0:
		return healthConfirmed
	case r.launches > 0 && now.Sub(r.firstLaunch) >= healthT:
		return healthUnhealthy
	case r.health.EnableFailed > 0 && now.Sub(r.enableFailedAt) >= healthT:
		return healthUnhealthy
	}
	return healthNotConfirmed
}

func (r *record) view(k Key, health string, now time.Time) LifetimeHealth {
	age := time.Duration(-1)
	if r.validExecs > 0 {
		age = now.Sub(r.lastValid)
	}
	return LifetimeHealth{
		TGID:         k.TGID,
		StartNS:      k.StartNS,
		State:        r.state.String(),
		Health:       health,
		EnableFailed: r.health.EnableFailed,
		Enabled:      r.health.Enabled,
		Execs:        r.health.Execs,
		ZeroTime:     max(r.health.ZeroTime, r.zeroTime),
		LastValidAge: age,
	}
}

// state, records and charged are test views.
func (l *Ledger) state(k Key) (State, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	if !ok || r.pending {
		return 0, false
	}
	return r.state, true
}

func (l *Ledger) records() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recs)
}

func (l *Ledger) charged(k Key) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[k]
	return ok && r.charged
}
