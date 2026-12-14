package gpuprobe

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"kernel.org/pub/linux/libs/security/libcap/cap"

	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/pidfd"
	"github.com/dpsoft/perf-agent/internal/proctree"
)

// The consumer half of the startup rendezvous. shim/core/enroll.h is the
// producer half and carries the full rationale; the short version is that the
// stack walk happens in the kernel, inside walk_step, at the instant the
// uprobe traps, so the CFI tables have to be in the BPF maps before the probe
// can fire. Nothing a consumer observes in userspace - a first batch, an mmap
// notification, an exec notification - happens before that, so registration
// driven by any of them is definitionally late: the sample that triggered it
// was already walked without tables, and so is everything that arrives during
// the compile. On an RTX 3090 that compile is ~73ms for libcuda's 135805 CFI
// entries against a ~540ms workload, which is the ~38% of sampled stacks
// issue #49 measured as lost.
//
// So the producer waits instead. A CUDA process's adapter is dlopened by the
// driver during cuInit, which is after libcuda and the application are mapped
// and before any kernel launch, and it blocks there until this listener has
// installed its tables. The window is closed rather than narrowed: there is
// no launch, therefore no probe, therefore no walk, until the reply goes out.
//
// # The address
//
// An abstract AF_UNIX name both ends derive independently from the shim's own
// device and inode:
//
//	@perfagent-gpu-enroll.v1.<dev_major>.<dev_minor>.<inode>
//
// The inode is the key because it is what a uprobe attaches to: a producer
// whose probes this consumer armed maps that inode by construction, and two
// consumers watching two different copies of the shim - the gate makes a
// private copy per run precisely so concurrent runs cannot collide - get two
// different names for free. No environment variable, no path agreement, and
// no cooperation from whoever launched the profiled process.
//
// # What it will not do
//
// The peer's PID comes from SO_PEERCRED, which the kernel fills in and no
// payload can forge, and the request is refused unless that PID actually maps
// the shim inode this consumer attached to. An arbitrary local process
// therefore cannot make a root profiler compile CFI for a PID of its
// choosing; the most it can do is re-enroll a process that is already being
// profiled, which costs a map lookup because pidRegistry.enroll never
// recompiles a PID that already holds tables.
//
// That leaves resource exhaustion rather than misdirection: the address is
// reachable by any local user who can read and map the shim, serve() is
// serial, and each admitted enrolment costs a /proc/<pid>/maps read plus a
// pid_mappings population - a fork loop of such processes could occupy the
// listener, expire genuine producers' budgets and churn the registry's
// bounded LRU. (The compile itself is largely amortised: TableStore keys on
// build-id, so a thousand processes mapping the same libLLVM pay for one.)
// enrollAdmission bounds it: a token bucket per peer uid and one for the
// listener as a whole, both refilled continuously, with refusal being
// instantaneous and counted in Stats.UnwindEnrollThrottled. A throttled
// producer is released immediately and takes the lazy path - the failure mode
// is a worse profile, never a stalled application.
//
// # The TOCTOU, and why it is benign
//
// SO_PEERCRED is stamped at connect time, but /proc/<pid>/maps is read
// afterwards, so in principle the peer could exit and its PID be recycled in
// between. In practice the peer is blocked reading the socket for the whole
// window, and even when it is not, the consequence is bounded: the maps read
// and the registration use the SAME later /proc read, so the tables installed
// are correct for whoever holds that PID now, not stale ones for the process
// that connected. Worse, that new process must ITSELF map the shim inode or
// the check refuses it - which makes it a legitimate producer. The cost of
// losing this race is therefore a wasted compile and an LRU slot, never a
// wrong stack. Accepted and documented rather than papered over with a
// pidfd dance that would still not be atomic against exec.
//
// # It is never fatal
//
// If the address cannot be bound - another consumer already has it, or
// abstract sockets are unavailable - Attach continues without a listener and
// every producer falls back to lazy registration, i.e. exactly the pre-#49
// behaviour. Stats.UnwindEnrollListening says which of the two a run had, so
// a degraded run is legible rather than silent.

// enrollReply is the single status byte the producer waits for.
const (
	enrollReplyOK      = 'K' // the walker has this PID's tables
	enrollReplyRefused = 'X' // it does not, and will not before you run
)

// enrollReplyTimeout bounds the reply write, and nothing else.
//
// Deliberately not a deadline over the whole handler: registration is a CFI
// compile, and a deadline set before it would expire during a legitimately
// slow one (a process mapping something libLLVM-sized) and then swallow the
// reply that the compile had just earned. The producer's own budget
// (PERFAGENT_GPU_ENROLL_TIMEOUT_MS, default 2s) is what bounds how long it
// waits; this end always tries to answer.
//
// One byte into a socket whose peer is blocked reading it cannot actually
// block, so this only ever fires for a producer that has already given up and
// gone - which is exactly when the accept loop must not be held.
const enrollReplyTimeout = 5 * time.Second

// The admission bucket. Sized so that a legitimate burst is never throttled
// and a fork loop is: 32 distinct CUDA processes started by one user inside a
// second is already far past any real workload, and an attacker's loop does
// thousands. A throttled producer is refused instantly and runs on the lazy
// path, so the cost of being wrong in the tight direction is a worse profile
// for that process, not a stalled one.
const (
	enrollUIDBurst    = 32
	enrollUIDRefill   = 32 // tokens per second
	enrollTotalBurst  = 96
	enrollTotalRefill = 96
	// enrollUIDTrackMax bounds the per-uid table itself, so the defence
	// cannot become the exhaustion. Beyond it, everything falls back to the
	// listener-wide bucket alone.
	enrollUIDTrackMax = 64
)

// enrollAdmission is a continuously refilled token bucket, one per peer uid
// plus one for the listener as a whole. Not safe for concurrent use; serve()
// is serial and calls it from one goroutine.
type enrollAdmission struct {
	now func() time.Time

	total    float64
	totalAt  time.Time
	perUID   map[uint32]*enrollBucket
	burst    float64
	refill   float64
	uidBurst float64
	uidFill  float64
}

type enrollBucket struct {
	tokens float64
	at     time.Time
}

func newEnrollAdmission(now func() time.Time) *enrollAdmission {
	return newAdmission(now, enrollUIDBurst, enrollUIDRefill, enrollTotalBurst, enrollTotalRefill)
}

// newAdmission is a pair of token buckets with the given sizes: per peer uid,
// and for the listener as a whole. The enroll and grant endpoints each have
// their own, sized for what they serve.
func newAdmission(now func() time.Time, uidBurst, uidRefill, totalBurst, totalRefill float64) *enrollAdmission {
	if now == nil {
		now = time.Now
	}
	return &enrollAdmission{
		now:      now,
		total:    totalBurst,
		totalAt:  now(),
		perUID:   map[uint32]*enrollBucket{},
		burst:    totalBurst,
		refill:   totalRefill,
		uidBurst: uidBurst,
		uidFill:  uidRefill,
	}
}

// admit spends one token from the uid's bucket and one from the listener's,
// and reports whether both had one. Neither is charged unless both could pay,
// so a uid that is already throttled cannot drain the shared bucket.
func (a *enrollAdmission) admit(uid uint32) bool {
	now := a.now()
	a.total = refillTokens(a.total, a.totalAt, now, a.refill, a.burst)
	a.totalAt = now

	b, tracked := a.perUID[uid]
	if !tracked {
		if len(a.perUID) >= enrollUIDTrackMax {
			// Reclaim first. A bucket that has refilled to its burst has not
			// been spent for a full window, so it is indistinguishable from
			// one that was never created: dropping it forgets nothing.
			// Without this, sixty-four one-shot uids would pin the table
			// forever and push every later producer - including the real one
			// - onto the shared bucket alone.
			a.sweepIdle(now)
		}
		if len(a.perUID) >= enrollUIDTrackMax {
			// Still full: every tracked uid is actively spending. Fall back
			// to the listener-wide bucket rather than growing without bound
			// or refusing outright.
			if a.total < 1 {
				return false
			}
			a.total--
			return true
		}
		b = &enrollBucket{tokens: a.uidBurst, at: now}
		a.perUID[uid] = b
	}
	b.tokens = refillTokens(b.tokens, b.at, now, a.uidFill, a.uidBurst)
	b.at = now

	if a.total < 1 || b.tokens < 1 {
		return false
	}
	a.total--
	b.tokens--
	return true
}

// sweepIdle drops every per-uid bucket that has refilled completely, i.e.
// every uid that has not spent a token for a full window. Their state carries
// no information a fresh bucket would not have.
func (a *enrollAdmission) sweepIdle(now time.Time) {
	for uid, b := range a.perUID {
		if refillTokens(b.tokens, b.at, now, a.uidFill, a.uidBurst) >= a.uidBurst {
			delete(a.perUID, uid)
		}
	}
}

func refillTokens(tokens float64, since, now time.Time, perSec, max float64) float64 {
	if d := now.Sub(since); d > 0 {
		tokens += d.Seconds() * perSec
	}
	if tokens > max {
		tokens = max
	}
	return tokens
}

// enrollAddress is the rendezvous name for shimPath. Both ends compute it
// from the same two numbers the kernel reports for the file, so they agree
// without exchanging anything.
func enrollAddress(shimPath string) (string, error) {
	dev, ino, err := enrollShimIdentity(shimPath)
	if err != nil {
		return "", err
	}
	return enrollAddressFor(dev, ino), nil
}

// enrollAddressFor is the one place the name is spelled, so the two callers
// that need it - the listener's bind and the tests' dial - cannot drift.
func enrollAddressFor(dev, ino uint64) string {
	return fmt.Sprintf("@perfagent-gpu-enroll.v1.%d.%d.%d",
		unix.Major(dev), unix.Minor(dev), ino)
}

// enrollShimIdentity returns the device and inode of shimPath AS
// /proc/<pid>/maps reports them, by mapping the file and reading our own maps.
//
// # Why not stat(2), which is obviously the right call
//
// Because on btrfs it returns a different device, and the rendezvous then has
// two ends computing two different socket names and never meeting. Measured on
// this machine, same file, same instant:
//
//	/tmp/file            (tmpfs)  stat=0:48  maps=0:48   agree
//	<repo>/shim/...      (btrfs)  stat=0:49  maps=0:34   MISMATCH
//	/bin/true            (btrfs)  stat=0:36  maps=0:34   MISMATCH
//
// They are genuinely different numbers, not a parsing bug. btrfs_getattr sets
// stat->dev to the SUBVOLUME's anonymous device, while show_map_vma prints
// inode->i_sb->s_dev, the filesystem's. Every btrfs subvolume gets its own
// anon_dev, so the two disagree for every file on a btrfs root - which is the
// Fedora default, and where the shim is built.
//
// This is what made the second CUDA attempt fail with enroll=no-listener and
// UnwindEnrollRequests:0 while both GPU-free gates passed: the gates put their
// shim copy in t.TempDir(), i.e. /tmp, i.e. tmpfs, where the two numbers agree.
//
// So the consumer derives its identity through exactly the mechanism the
// producer uses - map the file, ask /proc what the kernel calls it - and the
// two cannot disagree by construction. shim/core/enroll.cc reads the same
// field of the same file for the mapping that contains its own code.
func enrollShimIdentity(shimPath string) (dev, ino uint64, err error) {
	f, err := os.Open(shimPath)
	if err != nil {
		return 0, 0, fmt.Errorf("open shim %s: %w", shimPath, err)
	}
	defer func() { _ = f.Close() }()

	// One page, read-only, private: enough for the kernel to create a vma
	// whose maps line names the file. Never dereferenced.
	page, err := unix.Mmap(int(f.Fd()), 0, os.Getpagesize(),
		unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		return 0, 0, fmt.Errorf("mmap shim %s: %w", shimPath, err)
	}
	defer func() { _ = unix.Munmap(page) }()
	at := uint64(uintptr(unsafe.Pointer(&page[0])))

	maps, err := os.Open("/proc/self/maps")
	if err != nil {
		return 0, 0, fmt.Errorf("open /proc/self/maps: %w", err)
	}
	defer func() { _ = maps.Close() }()

	sc := bufio.NewScanner(maps)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		lo, hi, ok := parseMapsRange(fields[0])
		if !ok || at < lo || at >= hi {
			continue
		}
		maj, min, ok := parseMapsDev(fields[3])
		if !ok {
			continue
		}
		gotIno, perr := strconv.ParseUint(fields[4], 10, 64)
		if perr != nil || gotIno == 0 {
			continue
		}
		return unix.Mkdev(maj, min), gotIno, nil
	}
	if err := sc.Err(); err != nil {
		return 0, 0, fmt.Errorf("read /proc/self/maps: %w", err)
	}
	return 0, 0, fmt.Errorf("shim %s: own mapping not found in /proc/self/maps", shimPath)
}

// parseMapsRange splits the "lo-hi" address field of a maps line.
func parseMapsRange(field string) (lo, hi uint64, ok bool) {
	l, h, cut := strings.Cut(field, "-")
	if !cut {
		return 0, 0, false
	}
	lv, err := strconv.ParseUint(l, 16, 64)
	if err != nil {
		return 0, 0, false
	}
	hv, err := strconv.ParseUint(h, 16, 64)
	if err != nil {
		return 0, 0, false
	}
	return lv, hv, true
}

// enrollStats is the listener's slice of gpuprobe.Stats, under its own lock.
type enrollStats struct {
	acceptRetries uint64 // accepts that failed temporarily and were retried
	requests      uint64
	confirmed     uint64
	refused       uint64
	throttled     uint64
	failed        uint64
	// In quota mode: served clients this collector did not grant, and
	// unknown lifetimes that proved themselves by enrolling.
	noncompliant uint64
	adopted      uint64
	lastErr      string
}

// enrollListener serves the producer-side rendezvous for one consumer.
type enrollListener struct {
	ln *net.UnixListener
	// addr is the name this listener actually bound, surfaced as
	// Stats.UnwindEnrollAddress. It exists because "listening, nobody came"
	// and "the producer computed a different name" are indistinguishable from
	// the counters alone - every one of them reads zero either way - and
	// telling those two apart is what a whole CUDA round trip was spent on.
	// Printing the string both ends derive turns that into one glance.
	addr string
	reg  *pidRegistry
	// pid mirrors Config.PID: non-zero means this consumer's uprobes are
	// filtered to one process, so an enrollment from any other PID is
	// refused. The socket name is not PID-scoped and cannot be.
	pid    uint32
	serves admission // who this listener serves; see admissionFor
	// dev and ino identify the shim image a peer must have mapped. Read once
	// at construction: the file the uprobes are attached to cannot change
	// identity underneath a live link.
	dev, ino uint64
	// procRoot is "/proc" in production; tests point it at a fixture.
	procRoot string
	// requireUID, when set, is the only peer uid this listener will serve.
	// Nil for a privileged consumer, which legitimately profiles other
	// users' processes. See enrollRequiredUID.
	requireUID *uint32
	// admit bounds how fast one peer uid, and the listener as a whole, may
	// spend the single serving goroutine. Touched only from serve().
	admit *enrollAdmission

	// quota and follow are set in quota mode only. Each client is bound to
	// its own lifetime through the peer pidfd, classified against the
	// grants, and its CFI registered for that lifetime only; a client that
	// cannot be bound is refused with no registry work. An unknown lifetime
	// that enrolls is adopted (its CFI is installed, its charge unchanged).
	quota  *gpuquota.Ledger
	follow FollowSource
	// accept is ln.AcceptUnix, replaceable in tests.
	accept func() (*net.UnixConn, error)

	wg sync.WaitGroup

	mu    sync.Mutex
	stats enrollStats
}

// newEnrollListener binds the rendezvous for cfg's shim and starts serving.
//
// Must be called BEFORE the uprobe_multi link is created. Creating the link
// is what arms the shim's semaphores, and an armed semaphore is what makes a
// producer attempt the rendezvous; binding afterwards would leave a window in
// which a producer starts, finds nothing listening, and takes the lazy path -
// which is the bug.
func newEnrollListener(cfg Config, reg *pidRegistry) (*enrollListener, error) {
	l, err := buildEnrollListener(cfg, reg)
	if err != nil {
		return nil, err
	}
	l.start()
	return l, nil
}

// buildEnrollListener binds without serving. Split out so a test can settle
// state that serve() alone is allowed to touch afterwards - `admit` has no
// lock precisely because only the serving goroutine reaches it, and a test
// that reached in while it ran would be racing the code it is checking.
func buildEnrollListener(cfg Config, reg *pidRegistry) (*enrollListener, error) {
	// One derivation, used for BOTH the address and the peer identity check.
	// They have to be the same numbers: a consumer that bound one device and
	// checked peers against another would refuse every genuine producer.
	dev, ino, err := enrollShimIdentity(cfg.ShimPath)
	if err != nil {
		return nil, err
	}
	addr := enrollAddressFor(dev, ino)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("bind %s: %w", addr, err)
	}
	l := &enrollListener{
		ln:         ln,
		addr:       addr,
		reg:        reg,
		pid:        uint32(cfg.PID),
		serves:     admissionFor(cfg),
		dev:        dev,
		ino:        ino,
		procRoot:   "/proc",
		admit:      newEnrollAdmission(nil),
		requireUID: enrollRequiredUID(),
	}
	return l, nil
}

// start begins accepting. Separate from construction so buildEnrollListener's
// caller can finish arranging the listener before any peer can reach it.
func (l *enrollListener) start() {
	l.wg.Add(1)
	go l.serve()
}

// serve accepts one producer at a time.
//
// Serial on purpose. Each connection's work is a CFI compile, and the
// registry's own worker goroutine may be doing another; ehmaps' store and
// tracker are mutex-protected so concurrency would be safe, but it would not
// be useful - the cost is I/O-bound on reading .eh_frame, and N producers
// starting at once would only interleave into the same total. Serial keeps
// the ordering property this file exists for trivially true: the reply for a
// producer goes out after that producer's tables are installed, and nothing
// else can be half-installed at the time.
func (l *enrollListener) serve() {
	defer l.wg.Done()
	accept := l.accept
	if accept == nil {
		accept = l.ln.AcceptUnix
	}
	// The listener being closed ends it; temporary failures are retried.
	acceptLoop(accept, l.handle, func(err error) {
		l.mu.Lock()
		l.stats.acceptRetries++
		l.stats.lastErr = "accept: " + err.Error()
		l.mu.Unlock()
	})
}

// handle registers one producer and then releases it. Every early return
// leaves the producer released (the deferred Close is an EOF the producer
// reads as "no promise"), because a producer parked on a consumer that fell
// over is worse than a producer with frame-pointer stacks.
func (l *enrollListener) handle(conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()

	pid, uid, err := enrollPeerCreds(conn)
	if err != nil {
		// No credentials means no PID to register and none to refuse by
		// name. Counted as a refusal so the connection is never invisible.
		l.refuse(conn, "peer credentials: "+err.Error())
		return
	}
	// Cheapest check first, and before any /proc I/O: a caller that has
	// exhausted its budget must not be able to spend the listener's time on
	// the checks either.
	if !l.admit.admit(uid) {
		l.mu.Lock()
		l.stats.throttled++
		l.stats.lastErr = fmt.Sprintf("uid %d throttled at pid %d; enrolment rate exceeded", uid, pid)
		l.mu.Unlock()
		l.reply(conn, enrollReplyRefused)
		return
	}
	if l.requireUID != nil && uid != *l.requireUID {
		l.refuse(conn, fmt.Sprintf("pid %d has uid %d; this consumer is unprivileged and serves only uid %d",
			pid, uid, *l.requireUID))
		return
	}
	// Two independent reasons to refuse, both of which mean "this is not a
	// process whose stacks this consumer walks".
	if !l.serves.accept(pid) {
		l.refuse(conn, l.serves.why(pid, uid))
		return
	}
	mapped, err := procMapsHaveInode(l.procRoot, pid, l.dev, l.ino)
	if err != nil {
		l.refuse(conn, fmt.Sprintf("read maps for pid %d: %v", pid, err))
		return
	}
	if !mapped {
		l.refuse(conn, fmt.Sprintf("pid %d (uid %d) does not map the shim (dev %d:%d ino %d)",
			pid, uid, unix.Major(l.dev), unix.Minor(l.dev), l.ino))
		return
	}

	var quotaGen *proctree.Gen
	if l.quota != nil {
		gen, why := l.bindPeer(conn, pid)
		if why != "" {
			l.refuse(conn, why)
			return
		}
		switch l.quota.Enroll(gpuquota.Key{TGID: gen.TGID, StartNS: gen.StartNS}) {
		case gpuquota.EnrollNoncompliant:
			l.mu.Lock()
			l.stats.noncompliant++
			l.mu.Unlock()
		case gpuquota.EnrollAdopted:
			l.mu.Lock()
			l.stats.adopted++
			l.mu.Unlock()
		}
		quotaGen = &gen
	}

	l.mu.Lock()
	l.stats.requests++
	l.mu.Unlock()

	// The compile. The producer is blocked in its own init for the whole of
	// it, which is the point: nothing it does can reach a probe until the
	// reply below goes out.
	var (
		outcome enrollOutcome
		rerr    error
	)
	if quotaGen != nil {
		outcome, rerr = l.reg.enrollGen(pid, *quotaGen)
	} else {
		outcome, rerr = l.reg.enroll(pid)
	}
	switch outcome {
	case enrollInstalled, enrollAlreadyHeld:
		l.mu.Lock()
		l.stats.confirmed++
		l.mu.Unlock()
		l.reply(conn, enrollReplyOK)
	default:
		// The rendezvous happened and the tables still are not there. The
		// producer is released rather than parked - see the file comment -
		// and every stack it goes on to take is counted twice, once in
		// StacksWalkedNoTables and once in StacksNoTablesAfterEnroll.
		msg := "registration installed nothing"
		if rerr != nil {
			msg = rerr.Error()
		}
		l.mu.Lock()
		l.stats.failed++
		l.stats.lastErr = msg
		l.mu.Unlock()
		l.reply(conn, enrollReplyRefused)
	}
}

// bindPeer names the connecting process's own followed lifetime in quota
// mode: its pidfd (taken by the kernel at connect), the same process as the
// SO_PEERCRED pid, followed, and still alive after the follow lookup, so the
// lookup describes it and not a later holder of the number. A non-empty
// reason means it could not be bound.
func (l *enrollListener) bindPeer(conn *net.UnixConn, pid uint32) (proctree.Gen, string) {
	fd, err := pidfd.Peer(conn)
	if err != nil {
		return proctree.Gen{}, "peer pidfd: " + err.Error()
	}
	defer func() { _ = unix.Close(fd) }()
	tgid, err := pidfd.TGID(fd)
	if err != nil {
		return proctree.Gen{}, fmt.Sprintf("pid %d: peer identity: %v", pid, err)
	}
	if uint32(tgid) != pid { //nolint:gosec // a positive pid fits
		return proctree.Gen{}, fmt.Sprintf("peer pidfd names pid %d, credentials say %d", tgid, pid)
	}
	gen, followed, err := l.follow.Current(pid)
	if err != nil || !followed {
		return proctree.Gen{}, fmt.Sprintf("pid %d is not followed", pid)
	}
	if exited, err := pidfd.Exited(fd); err != nil || exited {
		return proctree.Gen{}, fmt.Sprintf("pid %d exited before its enrolment was bound", pid)
	}
	return gen, ""
}

// refuse turns a connection away without registering anything: it is not a
// producer this consumer is responsible for, or it could not be identified.
func (l *enrollListener) refuse(conn *net.UnixConn, reason string) {
	l.mu.Lock()
	l.stats.refused++
	l.stats.lastErr = reason
	l.mu.Unlock()
	l.reply(conn, enrollReplyRefused)
}

// reply hands the producer its status byte. A failed write is not worth
// retrying: the producer's own timeout releases it either way.
func (l *enrollListener) reply(conn *net.UnixConn, b byte) {
	_ = conn.SetWriteDeadline(time.Now().Add(enrollReplyTimeout))
	_, _ = conn.Write([]byte{b})
}

// snapshot copies the counters out for Stats.
func (l *enrollListener) snapshot() enrollStats {
	if l == nil {
		return enrollStats{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stats
}

// address is the bound rendezvous name, or "" when nothing is bound.
func (l *enrollListener) address() string {
	if l == nil {
		return ""
	}
	return l.addr
}

// close stops accepting and waits for the goroutine. Safe on a nil listener
// (Attach could not bind one) and idempotent.
func (l *enrollListener) close() error {
	if l == nil {
		return nil
	}
	err := l.ln.Close()
	l.wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// enrollRequiredUID returns the single peer uid this consumer will serve, or
// nil when it will serve any.
//
// The uid is deliberately NOT a blanket authorisation check. A root profiler
// legitimately profiles processes belonging to other users - refusing
// anything but its own euid would turn the rendezvous off in the commonest
// production shape and silently restore the pre-#49 loss. What authorises a
// peer in general is procMapsHaveInode: it maps the very inode this
// consumer's uprobes are attached to.
//
// The exception is strictly additive. A consumer running as a non-root user
// WITHOUT CAP_SYS_PTRACE cannot read another user's /proc/<pid>/maps at all,
// so it could never have served that producer: pinning it to its own uid
// refuses nothing it could have done, and closes the rendezvous to every
// other local user on a multi-user box. Privileged consumers - root, or
// setcap'd with CAP_SYS_PTRACE - keep the inode check alone.
//
// Permitted as well as Effective: a setcap'd binary has not promoted
// Permitted yet, and gating on Effective alone would misread it as
// unprivileged.
func enrollRequiredUID() *uint32 {
	if os.Geteuid() == 0 {
		return nil
	}
	if caps := cap.GetProc(); caps != nil {
		for _, flag := range []cap.Flag{cap.Permitted, cap.Effective} {
			if have, err := caps.GetFlag(flag, cap.SYS_PTRACE); err == nil && have {
				return nil
			}
		}
	}
	uid := uint32(os.Geteuid())
	return &uid
}

// enrollPeerCreds reads the connecting process's PID and uid out of
// SO_PEERCRED. The kernel stamps both at connect time from the peer's own
// task, so neither can be forged by anything the peer sends.
//
// The uid is the accounting key for the rate limiter, a name in the error
// string when something is refused, and - only for an unprivileged consumer -
// the check in enrollRequiredUID.
func enrollPeerCreds(conn *net.UnixConn) (pid, uid uint32, err error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var ucred *unix.Ucred
	var inner error
	if cerr := raw.Control(func(fd uintptr) {
		ucred, inner = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); cerr != nil {
		return 0, 0, cerr
	}
	if inner != nil {
		return 0, 0, inner
	}
	if ucred == nil || ucred.Pid <= 0 {
		return 0, 0, errors.New("no peer pid")
	}
	return uint32(ucred.Pid), ucred.Uid, nil
}

// procMapsHaveInode reports whether pid maps the file identified by dev and
// ino. This is the same identity a uprobe attaches to, so it answers exactly
// the question that matters: is this a process whose probes this consumer
// armed?
//
// procRoot is a parameter so the parsing can be tested against a fixture
// without a live process of a known layout.
func procMapsHaveInode(procRoot string, pid uint32, dev, ino uint64) (bool, error) {
	f, err := os.Open(fmt.Sprintf("%s/%d/maps", procRoot, pid))
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	wantMaj, wantMin := unix.Major(dev), unix.Minor(dev)
	sc := bufio.NewScanner(f)
	// A CUDA process's maps is a few hundred lines; the default 64KiB token
	// limit is far past the longest of them.
	for sc.Scan() {
		// 7fc9a0a00000-7fc9a0a21000 r-xp 00001000 08:02 4242 /lib/libshim.so
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		gotIno, err := strconv.ParseUint(fields[4], 10, 64)
		// Inode 0 is an anonymous mapping - the stack, the heap, a private
		// arena. No uprobe can be attached to one, so it can never be the
		// shim, and matching it would turn "the shim is not mapped" into
		// "the shim is mapped" for any caller that passed a zero inode.
		if err != nil || gotIno == 0 || gotIno != ino {
			continue
		}
		maj, min, ok := parseMapsDev(fields[3])
		if !ok || maj != wantMaj || min != wantMin {
			continue
		}
		return true, nil
	}
	return false, sc.Err()
}

// parseMapsDev splits the "major:minor" field of a /proc/<pid>/maps line,
// which is hex, into the decimal numbers unix.Major/unix.Minor produce.
func parseMapsDev(field string) (uint32, uint32, bool) {
	maj, min, ok := strings.Cut(field, ":")
	if !ok {
		return 0, 0, false
	}
	mj, err := strconv.ParseUint(maj, 16, 32)
	if err != nil {
		return 0, 0, false
	}
	mn, err := strconv.ParseUint(min, 16, 32)
	if err != nil {
		return 0, 0, false
	}
	return uint32(mj), uint32(mn), true
}
