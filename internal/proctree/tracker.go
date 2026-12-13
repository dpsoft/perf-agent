package proctree

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/ringbuf"
)

// Config configures a Tracker.
type Config struct {
	RootTGID       uint32
	ReconcileEvery time.Duration // default 1 s
	TombstoneTTL   time.Duration // default 5 s
	Logf           func(string, ...any)

	dropEvent func(event) bool // test seam: drop a ring event before the mirror sees it
}

type trackerState int

const (
	stateLoaded trackerState = iota
	stateRunning
	stateFrozen
	stateClosed
)

type cmdKind int

const (
	cmdFreeze cmdKind = iota
	cmdReport
	cmdClose
)

type command struct {
	kind  cmdKind
	reply chan Report
}

// Tracker follows a process and its descendants. The kernel map is the
// membership; the tracker mirrors it into ordered subscriber callbacks and
// answers exact-generation queries from the kernel.
//
// States: loaded -> running -> frozen -> closed. While running or frozen,
// only the tracker goroutine touches the mirror; Freeze, Report and Close are
// messages to it. Before Run they execute inline under stateMu.
type Tracker struct {
	cfg  Config
	kt   *kernelTree
	rd   *ringbuf.Reader
	boot BootstrapResult

	stateMu sync.Mutex
	state   trackerState
	subs    []Subscriber
	mirror  *mirror
	cached  *Report

	// qmu orders kernel queries (Current, ContainsGen, Map) against Close.
	qmu     sync.RWMutex
	qclosed bool

	viewMu sync.RWMutex
	view   map[uint32]Member // current member per TGID, for Comm and labels
	comms  map[uint32]string // last known name per TGID, including exited ones

	failMu   sync.Mutex
	failures map[Signal]uint64

	reconcileErrors uint64 // tracker goroutine only

	// The dispatch gate. Every subscriber callback is admitted under gateMu
	// and registered in inflight before it runs; Freeze closes the gate
	// under the same lock, so once it has joined inflight no callback can
	// start again. freezeAck bounds how long Freeze waits for the loop.
	gateMu     sync.Mutex
	gateClosed bool
	inflight   sync.WaitGroup
	freezeAck  time.Duration

	eventCh  chan event
	cmdCh    chan command
	stop     chan struct{}
	loopDone chan struct{}
	readerWG sync.WaitGroup
}

// Start resolves the root, loads and attaches the tracker, and bootstraps
// the existing descendants. The ring is drained after every bootstrap pass,
// so a burst of overflow records cannot outgrow it between passes.
func Start(cfg Config) (*Tracker, error) {
	if cfg.ReconcileEvery <= 0 {
		cfg.ReconcileEvery = time.Second
	}
	if cfg.TombstoneTTL <= 0 {
		cfg.TombstoneTTL = tombstoneTTL
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if err := requireLeader(cfg.RootTGID); err != nil {
		return nil, err
	}

	kt, err := loadKernelTree(cfg.RootTGID)
	if err != nil {
		return nil, err
	}
	t := &Tracker{
		cfg:       cfg,
		kt:        kt,
		failures:  make(map[Signal]uint64),
		view:      make(map[uint32]Member),
		eventCh:   make(chan event, 4096),
		cmdCh:     make(chan command),
		stop:      make(chan struct{}),
		loopDone:  make(chan struct{}),
		freezeAck: 5 * time.Second,
	}
	t.mirror = newMirror(time.Now, nil)
	t.mirror.commOf = procComm
	t.mirror.ttl = cfg.TombstoneTTL

	fail := func(err error) (*Tracker, error) {
		if t.rd != nil {
			_ = t.rd.Close()
		}
		_ = kt.close()
		return nil, err
	}
	if t.rd, err = ringbuf.NewReader(kt.objs.ProctreeEvents); err != nil {
		return fail(fmt.Errorf("open proctree ring: %w", err))
	}
	if err := kt.attachLifecycle(); err != nil {
		return fail(err)
	}
	res, err := bootstrap(drainingRunner{kt, t.drainRing}, cfg.RootTGID)
	if errors.Is(err, ErrRootNotFound) {
		return fail(fmt.Errorf("process %d not found: %w", cfg.RootTGID, err))
	}
	if err != nil {
		return fail(err)
	}
	t.boot = res
	if err := checkCurrentQuery(kt.current, res.Root); err != nil {
		return fail(err)
	}
	t.drainRing()
	t.rd.SetDeadline(time.Time{})
	t.reconcileOnce()
	return t, nil
}

// requireLeader refuses a thread ID: following works on processes.
func requireLeader(pid uint32) error {
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return fmt.Errorf("process %d not found: %w", pid, ErrRootNotFound)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "Tgid:"); ok {
			tgid, err := strconv.ParseUint(strings.TrimSpace(v), 10, 32)
			if err != nil {
				return fmt.Errorf("read tgid of %d: %w", pid, err)
			}
			if uint32(tgid) != pid {
				return fmt.Errorf("pid %d is a thread of process %d; pass the process ID", pid, tgid)
			}
			return nil
		}
	}
	return fmt.Errorf("read tgid of %d: no Tgid line", pid)
}

// drainingRunner drains the ring after every bootstrap pass.
type drainingRunner struct {
	*kernelTree
	drain func()
}

func (d drainingRunner) runPass() error {
	err := d.kernelTree.runPass()
	d.drain()
	return err
}

// startupDrainBudget is about two full rings of 48-byte records.
const startupDrainBudget = 2 * (256 << 10) / 48

// drainRing applies every record already in the ring, without blocking.
// It runs only before the reader goroutine exists.
func (t *Tracker) drainRing() {
	t.rd.SetDeadline(time.Now())
	var rec ringbuf.Record
	// Bounded: a churning tree can keep the ring non-empty indefinitely,
	// and the deadline only limits waiting once it is empty. What is left
	// is applied by the reader goroutine or repaired by reconciliation.
	for range startupDrainBudget {
		if t.rd.ReadInto(&rec) != nil {
			break
		}
		if ev, ok := decodeEvent(rec.RawSample); ok && (t.cfg.dropEvent == nil || !t.cfg.dropEvent(ev)) {
			t.mirror.apply(ev)
		}
	}
}

func decodeEvent(raw []byte) (event, bool) {
	var e proctreeProctreeEvent
	if err := binary.Read(bytes.NewReader(raw), binary.NativeEndian, &e); err != nil {
		return event{}, false
	}
	comm := make([]byte, 0, len(e.Comm))
	for _, c := range e.Comm {
		if c == 0 {
			break
		}
		comm = append(comm, byte(c))
	}
	return event{
		kind:    e.Kind,
		gen:     Gen{TGID: e.Tgid, StartNS: e.StartNs},
		creator: e.CreatorTgid,
		execRev: e.ExecRev,
		comm:    string(comm),
	}, true
}

// Map is the kernel membership map, for profilers to share in follow mode.
func (t *Tracker) Map() *ebpf.Map { return t.kt.objs.Followed }

// ContainsGen reports whether the exact generation g is followed. A lookup
// failure is an error, never "not followed".
func (t *Tracker) ContainsGen(g Gen) (bool, error) {
	t.qmu.RLock()
	defer t.qmu.RUnlock()
	if t.qclosed {
		return false, errors.New("proctree: tracker closed")
	}
	_, ok, err := t.kt.lookup(g)
	return ok, err
}

// Current reports which generation pid is now and whether it is followed,
// from the kernel (see kernelTree.current). It runs on the caller's
// goroutine and never waits on the tracker loop.
func (t *Tracker) Current(pid uint32) (Gen, bool, error) {
	t.qmu.RLock()
	defer t.qmu.RUnlock()
	if t.qclosed {
		return Gen{}, false, errors.New("proctree: tracker closed")
	}
	return t.kt.current(pid)
}

// Followed lists every generation the kernel map follows right now, read
// from the map itself: complete from the end of Start, before Run has
// published a view. An iteration error is an error, never a short list.
func (t *Tracker) Followed() ([]Gen, error) {
	t.qmu.RLock()
	defer t.qmu.RUnlock()
	if t.qclosed {
		return nil, errors.New("proctree: tracker closed")
	}
	snap, err := t.kt.snapshot()
	if err != nil {
		return nil, err
	}
	return slices.Collect(maps.Keys(snap)), nil
}

// Members returns the current member of every followed TGID.
func (t *Tracker) Members() []Member {
	t.viewMu.RLock()
	defer t.viewMu.RUnlock()
	out := make([]Member, 0, len(t.view))
	for _, m := range t.view {
		out = append(out, m)
	}
	return out
}

// Comm is the last known command name of tgid: its current member's, or,
// once the process is gone, the last one seen for it.
func (t *Tracker) Comm(tgid uint32) string {
	t.viewMu.RLock()
	defer t.viewMu.RUnlock()
	if m, ok := t.view[tgid]; ok && m.Comm != "" {
		return m.Comm
	}
	return t.comms[tgid]
}

// SampleLabels are the labels a sample of tgid carries in follow mode.
func (t *Tracker) SampleLabels(tgid uint32) map[string]string {
	return map[string]string{"pid": strconv.FormatUint(uint64(tgid), 10), "comm": t.Comm(tgid)}
}

// Subscribe adds s. It must be called before Run.
func (t *Tracker) Subscribe(s Subscriber) {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	if t.state == stateLoaded {
		t.subs = append(t.subs, s)
	}
}

// CountFailure counts a subscriber failure reported outside a callback.
// Safe from any goroutine.
func (t *Tracker) CountFailure(s Signal) {
	t.failMu.Lock()
	t.failures[s]++
	t.failMu.Unlock()
}

// Run replays the current members as Added, then serves the ring and the
// reconcile ticker on the tracker goroutine. Run after Close is a no-op.
func (t *Tracker) Run() {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	if t.state != stateLoaded {
		return
	}
	gated := make([]Subscriber, len(t.subs))
	for i, s := range t.subs {
		gated[i] = gatedSub{t: t, s: s}
	}
	t.state = stateRunning
	t.readerWG.Go(t.readRing)
	// The replay runs on the tracker goroutine, not here under stateMu: a
	// subscriber stuck in its first callback must not keep Freeze from
	// taking stateMu and closing the dispatch gate.
	go t.loop(gated)
}

func (t *Tracker) readRing() {
	var rec ringbuf.Record
	for {
		if err := t.rd.ReadInto(&rec); err != nil {
			return // closed
		}
		ev, ok := decodeEvent(rec.RawSample)
		if !ok || (t.cfg.dropEvent != nil && t.cfg.dropEvent(ev)) {
			continue
		}
		select {
		case t.eventCh <- ev:
		case <-t.stop:
			return
		}
	}
}

func (t *Tracker) loop(subs []Subscriber) {
	defer close(t.loopDone)
	t.mirror.attach(subs)
	t.publish()
	tick := time.NewTicker(t.cfg.ReconcileEvery)
	defer tick.Stop()
	for {
		select {
		case ev := <-t.eventCh:
			t.mirror.apply(ev)
			t.publish()
		case <-tick.C:
			t.tick()
		case c := <-t.cmdCh:
			switch c.kind {
			case cmdFreeze:
				t.freezeNow()
				c.reply <- Report{}
			case cmdReport:
				c.reply <- t.buildReport()
			case cmdClose:
				c.reply <- t.buildReport()
				return
			}
		}
	}
}

// drainBatch applies at most what was queued on ch when it started, so a
// producer that keeps refilling ch cannot hold the loop away from its
// commands.
func drainBatch(ch chan event, apply func(event)) {
	for range len(ch) {
		apply(<-ch)
	}
}

// tick drains what is queued, then reconciles against the kernel snapshot.
func (t *Tracker) tick() {
	drainBatch(t.eventCh, t.mirror.apply)
	t.reconcileOnce()
	t.mirror.expire(time.Now())
	t.publish()
}

func (t *Tracker) reconcileOnce() {
	live, err := t.kt.snapshot()
	if err != nil {
		t.reconcileErrors++ // a partial view retires nothing
		return
	}
	t.mirror.reconcile(live, func(g Gen) (bool, error) {
		_, ok, err := t.kt.lookup(g)
		return !ok, err
	})
	t.publish()
}

// freezeNow silences the mirror first, then applies at most what was queued
// at that instant, then reconciles once more, all silently.
func (t *Tracker) freezeNow() {
	t.mirror.freeze()
	drainBatch(t.eventCh, t.mirror.apply)
	t.reconcileOnce()
}

func (t *Tracker) publish() {
	cur := t.mirror.currentMembers()
	view := make(map[uint32]Member, len(cur))
	for _, m := range cur {
		view[m.TGID] = m
	}
	changed := t.mirror.takeCommChanges()
	t.viewMu.Lock()
	t.view = view
	if len(changed) > 0 {
		if t.comms == nil {
			t.comms = make(map[uint32]string, len(changed))
		}
		maps.Copy(t.comms, changed)
	}
	t.viewMu.Unlock()
}

func (t *Tracker) buildReport() Report {
	c := t.mirror.counters()
	r := Report{
		FollowedTotal: c.Total, FollowedPeak: c.Peak,
		OverflowProcesses: c.OverflowProcesses, Overflow: c.Overflow, OverflowSaturated: c.OverflowSaturated,
		BootstrapPasses: t.boot.Passes, BootstrapConverged: t.boot.Converged, BootstrapScanErrors: t.boot.ScanErrors,
		ReconcileErrors: t.reconcileErrors, ConfirmErrors: c.ConfirmErrors,
		RepairAdded: c.RepairAdded, RepairRemoved: c.RepairRemoved, ExecRepaired: c.ExecRepaired,
		PIDReused: c.PIDReused, StaleIgnored: c.StaleIgnored,
		TombstoneEvictedEarly: c.TombstoneEvictedEarly, TombstoneDroppedFrozen: c.TombstoneDroppedFrozen,
		TombstonePeak: c.TombstonePeak,
		Failures:      c.Failures,
	}
	if st, err := t.kt.stats(); err == nil {
		r.OverflowAttempts, r.RingbufLost = st.OverflowAttempts, st.RingLost
	}
	t.failMu.Lock()
	for s, n := range t.failures {
		r.Failures[s] += n
	}
	t.failMu.Unlock()
	return r
}

func (t *Tracker) send(kind cmdKind) Report {
	reply := make(chan Report, 1)
	t.cmdCh <- command{kind: kind, reply: reply}
	return <-reply
}

// Freeze stops every callback for good; membership keeps updating silently.
//
// Fail-safe: the first thing it does, before anything that can fail, is
// close the dispatch gate, which is irrevocable. Then it asks the loop to
// freeze the mirror (drain what is queued, reconcile once more), waiting at
// most freezeAck. If the loop does not answer in time (a callback is stuck),
// Freeze joins the callbacks already in flight and returns a diagnostic
// error; either way no callback is ever delivered after it returns, and
// nothing is torn down. After Close it is a no-op.
func (t *Tracker) Freeze() error {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	t.closeGate()
	switch t.state {
	case stateLoaded:
		t.mirror.freeze()
	case stateRunning:
		t.state = stateFrozen
		reply := make(chan Report, 1)
		select {
		case t.cmdCh <- command{kind: cmdFreeze, reply: reply}:
			select {
			case <-reply:
			case <-time.After(t.freezeAck):
				t.inflight.Wait()
				return fmt.Errorf("proctree: tracker loop did not finish freezing within %v; dispatch is closed", t.freezeAck)
			}
		case <-time.After(t.freezeAck):
			t.inflight.Wait()
			return fmt.Errorf("proctree: tracker loop did not acknowledge freeze within %v; dispatch is closed", t.freezeAck)
		}
	}
	t.inflight.Wait()
	return nil
}

func (t *Tracker) closeGate() {
	t.gateMu.Lock()
	t.gateClosed = true
	t.gateMu.Unlock()
}

// gatedSub admits a callback only while the gate is open, and registers it
// as in flight under the same lock.
type gatedSub struct {
	t *Tracker
	s Subscriber
}

func (g gatedSub) admit() bool {
	g.t.gateMu.Lock()
	defer g.t.gateMu.Unlock()
	if g.t.gateClosed {
		return false
	}
	g.t.inflight.Add(1)
	return true
}

func (g gatedSub) Added(m Member) error {
	if !g.admit() {
		return nil
	}
	defer g.t.inflight.Done()
	return g.s.Added(m)
}

func (g gatedSub) Exec(m Member) error {
	if !g.admit() {
		return nil
	}
	defer g.t.inflight.Done()
	return g.s.Exec(m)
}

func (g gatedSub) Removed(gen Gen) error {
	if !g.admit() {
		return nil
	}
	defer g.t.inflight.Done()
	return g.s.Removed(gen)
}

func (g gatedSub) Signal() Signal { return g.s.Signal() }

// Report returns the current report, or the cached one after Close.
func (t *Tracker) Report() Report {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	switch t.state {
	case stateClosed:
		return cloneReport(*t.cached)
	case stateLoaded:
		return t.buildReport()
	default:
		return t.send(cmdReport)
	}
}

// Close stops the tracker goroutine and the ring reader, closes the links
// and maps, and caches the final report. It delivers no callbacks. A second
// Close returns nil.
func (t *Tracker) Close() error {
	t.stateMu.Lock()
	defer t.stateMu.Unlock()
	var r Report
	switch t.state {
	case stateClosed:
		return nil
	case stateLoaded:
		r = t.buildReport()
	default:
		r = t.send(cmdClose)
		<-t.loopDone
	}
	close(t.stop)
	err := t.rd.Close() // Close, not SetDeadline: it interrupts a blocked read
	t.readerWG.Wait()
	t.qmu.Lock()
	t.qclosed = true
	err = errors.Join(err, t.kt.close())
	t.qmu.Unlock()
	t.cached = &r
	t.state = stateClosed
	return err
}

func cloneReport(r Report) Report {
	r.Overflow = append([]OverflowEntry(nil), r.Overflow...)
	r.Failures = maps.Clone(r.Failures)
	return r
}

// procComm reads /proc/<tgid>/comm, or "" when the process is gone.
func procComm(tgid uint32) string {
	b, err := os.ReadFile("/proc/" + strconv.FormatUint(uint64(tgid), 10) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// checkCurrentQuery runs the authoritative membership query on the root just
// seeded, once, before anything relies on it. Bootstrap works on kernels
// whose task iterator ignores the pidfd filter (before 6.1); the query does
// not, and every owner would then fail one by one during the capture.
func checkCurrentQuery(current func(uint32) (Gen, bool, error), root Gen) error {
	g, ok, err := current(root.TGID)
	switch {
	case err != nil:
		return fmt.Errorf("follow mode needs Linux 6.1 or newer (a pidfd-filtered task iterator): querying the root: %w", err)
	case !ok || g != root:
		return fmt.Errorf("follow mode needs Linux 6.1 or newer (a pidfd-filtered task iterator): the query on root %d returned %v (followed %v)", root.TGID, g, ok)
	}
	return nil
}
