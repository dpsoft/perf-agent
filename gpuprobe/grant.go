package gpuprobe

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/pidfd"
)

// The grant endpoint: a grant-mode shim asks it for permission before it
// loads CUPTI, and stays dormant for life unless it reads 'G'. See
// shim/core/activation.h for the client half.
//
// The client speaks first with exactly grantRequestBytes and waits for one
// byte. Anything malformed is closed without a reply, which the client reads
// as dormant. A request is decided only for a process the follow tracker
// follows, identified by the pidfd the kernel took at connect(2), so the
// decision is bound to one process lifetime even if its number is reused.
const (
	grantReplyGrant = 'G'
	grantReplyDeny  = 'D'

	// grantReadMax bounds what one request may send; grantReadTimeout bounds
	// how long it may take to send it.
	grantReadMax     = 64
	grantReadTimeout = 100 * time.Millisecond
	// grantWriteTimeout bounds the reply write. One write attempt, no retry.
	grantWriteTimeout = 100 * time.Millisecond

	// The grant admission bucket: sized for a startup burst of workers, per
	// uid, and separate from enroll's. The listener-wide bucket is a backstop
	// across uids.
	grantUIDBurst    = 256
	grantUIDRefill   = 64
	grantTotalBurst  = 1024
	grantTotalRefill = 256
)

// grantRequestBytes: "GRANT1", protocol version 1, intent 'A' (activate).
var grantRequestBytes = []byte{'G', 'R', 'A', 'N', 'T', '1', 0x01, 'A'}

// grantAddressFor is the grant endpoint's abstract name for a shim image.
func grantAddressFor(dev, ino uint64) string {
	return fmt.Sprintf("@perfagent-gpu-grant.v1.%d.%d.%d", unix.Major(dev), unix.Minor(dev), ino)
}

// grantWatcher is the death watcher the listener hands pidfds to. Add owns
// fd on every path: it closes it on any error.
type grantWatcher interface {
	Add(k gpuquota.Key, fd int) error
}

type grantStats struct {
	acceptRetries uint64 // accepts that failed temporarily and were retried
	requests      uint64 // well-formed requests from an identified peer
	malformed     uint64 // closed without a reply: bad framing
	dropped       uint64 // closed without a reply: not a live, followed lifetime
	throttled     uint64
	lastErr       string
}

// grantListener serves the grant endpoint for one shim image.
type grantListener struct {
	ln     *net.UnixListener
	addr   string
	follow FollowSource
	ledger *gpuquota.Ledger
	watch  grantWatcher
	// requireUID, when set, is the only peer uid served; the same rule as
	// the enroll endpoint (see enrollRequiredUID).
	requireUID *uint32
	// admit is touched only by the serving goroutine.
	admit *enrollAdmission
	// accept is ln.AcceptUnix, replaceable in tests.
	accept func() (*net.UnixConn, error)

	once sync.Once
	wg   sync.WaitGroup

	mu    sync.Mutex
	stats grantStats
}

// bindGrantListener binds the grant endpoint and does not serve: clients
// that connect wait in the backlog until serve, after bootstrap accounting.
func bindGrantListener(dev, ino uint64, follow FollowSource, ledger *gpuquota.Ledger, watch grantWatcher) (*grantListener, error) {
	addr := grantAddressFor(dev, ino)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("bind %s: %w", addr, err)
	}
	return &grantListener{
		ln:         ln,
		addr:       addr,
		follow:     follow,
		ledger:     ledger,
		watch:      watch,
		requireUID: enrollRequiredUID(),
		admit:      newAdmission(nil, grantUIDBurst, grantUIDRefill, grantTotalBurst, grantTotalRefill),
	}, nil
}

// serve starts accepting, once. Serial: a decision does no slow work, and
// one goroutine makes "the first request of a lifetime decides" true by
// construction.
func (g *grantListener) serve() {
	g.once.Do(func() {
		accept := g.accept
		if accept == nil {
			accept = g.ln.AcceptUnix
		}
		g.wg.Go(func() {
			acceptLoop(accept, g.handle, func(err error) {
				g.note(func(s *grantStats) { s.acceptRetries++ }, "accept: "+err.Error())
			})
		})
	})
}

// acceptLoop serves connections until the listener closes. A temporary
// accept failure (out of descriptors or memory, a peer gone before it was
// accepted) is counted and retried after a short backoff, as net/http does:
// giving up would leave every later worker waiting out its whole budget
// inside its own cuInit for the rest of the run. Any other error ends it.
func acceptLoop(accept func() (*net.UnixConn, error), handle func(*net.UnixConn), retried func(error)) {
	const first, most = 5 * time.Millisecond, time.Second
	backoff := first
	for {
		conn, err := accept()
		if err == nil {
			backoff = first
			handle(conn)
			continue
		}
		if !temporaryAccept(err) {
			return
		}
		retried(err)
		time.Sleep(backoff)
		backoff = min(2*backoff, most)
	}
}

func temporaryAccept(err error) bool {
	for _, e := range []error{unix.EMFILE, unix.ENFILE, unix.ENOBUFS, unix.ENOMEM, unix.ECONNABORTED, unix.EINTR} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func (g *grantListener) address() string {
	if g == nil {
		return ""
	}
	return g.addr
}

func (g *grantListener) snapshot() grantStats {
	if g == nil {
		return grantStats{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stats
}

// close stops accepting and waits for the serving goroutine. Idempotent.
func (g *grantListener) close() error {
	if g == nil {
		return nil
	}
	err := g.ln.Close()
	g.wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (g *grantListener) note(f func(*grantStats), msg string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(&g.stats)
	if msg != "" {
		g.stats.lastErr = msg
	}
}

// readRequest reads at most grantReadMax bytes within grantReadTimeout and
// reports whether they are exactly one well-formed request.
func readRequest(conn *net.UnixConn) bool {
	_ = conn.SetReadDeadline(time.Now().Add(grantReadTimeout))
	buf := make([]byte, grantReadMax)
	got := 0
	for got < len(grantRequestBytes) {
		n, err := conn.Read(buf[got:])
		got += n
		if err != nil {
			break
		}
	}
	return got == len(grantRequestBytes) && bytes.Equal(buf[:got], grantRequestBytes)
}

// handle decides one request. Every early return without a reply is an EOF
// the client reads as dormant; nothing is charged for it.
func (g *grantListener) handle(conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()

	if !readRequest(conn) {
		g.note(func(s *grantStats) { s.malformed++ }, "malformed grant request")
		return
	}

	fd, err := pidfd.Peer(conn)
	if err != nil {
		g.note(func(s *grantStats) { s.dropped++ }, "peer pidfd: "+err.Error())
		return
	}
	owned := true // until the watcher takes it
	defer func() {
		if owned {
			_ = unix.Close(fd)
		}
	}()
	tgid, err := pidfd.TGID(fd)
	if err != nil {
		g.note(func(s *grantStats) { s.dropped++ }, "peer identity: "+err.Error())
		return
	}
	if leader, err := pidfd.IsLeader(tgid); err != nil || !leader {
		g.note(func(s *grantStats) { s.dropped++ }, fmt.Sprintf("pid %d is not a thread-group leader", tgid))
		return
	}

	_, uid, err := enrollPeerCreds(conn)
	if err != nil {
		g.note(func(s *grantStats) { s.dropped++ }, "peer credentials: "+err.Error())
		return
	}
	if g.requireUID != nil && uid != *g.requireUID {
		g.note(func(s *grantStats) { s.dropped++ }, fmt.Sprintf("pid %d has uid %d; this collector serves only uid %d", tgid, uid, *g.requireUID))
		return
	}
	if !g.admit.admit(uid) {
		g.ledger.Throttled()
		g.note(func(s *grantStats) { s.throttled++ }, fmt.Sprintf("uid %d throttled at pid %d", uid, tgid))
		_, _ = g.reply(conn, grantReplyDeny)
		return
	}

	// Bind the request to one followed lifetime: the follow entry for the
	// number, then proof that the pidfd's process still lives. While it
	// lives its number cannot be reused, so the entry is its own.
	gen, followed, err := g.follow.Current(uint32(tgid)) //nolint:gosec // a positive pid fits
	if err != nil || !followed {
		g.note(func(s *grantStats) { s.dropped++ }, fmt.Sprintf("pid %d is not followed", tgid))
		return
	}
	if exited, err := pidfd.Exited(fd); err != nil || exited {
		g.note(func(s *grantStats) { s.dropped++ }, fmt.Sprintf("pid %d exited before its request was decided", tgid))
		return
	}
	k := gpuquota.Key{TGID: uint32(tgid), StartNS: gen.StartNS} //nolint:gosec // a positive pid fits
	g.note(func(s *grantStats) { s.requests++ }, "")

	var d gpuquota.Decision
	switch st := g.ledger.Begin(k); st.Kind {
	case gpuquota.StepReserved, gpuquota.StepNeedsWatch:
		owned = false
		addErr := g.watch.Add(k, fd)
		d = g.ledger.Attach(k, addErr == nil)
	default:
		d = st.Decision
	}
	if d.Drop {
		g.note(func(s *grantStats) { s.dropped++ }, fmt.Sprintf("pid %d died while its request was decided", tgid))
		return
	}
	n, werr := g.reply(conn, d.Reply)
	if d.Reply == grantReplyGrant {
		g.ledger.FirstWrite(k, n == 0 && werr != nil)
	}
}

// reply writes the one reply byte, once.
func (g *grantListener) reply(conn *net.UnixConn, b byte) (int, error) {
	_ = conn.SetWriteDeadline(time.Now().Add(grantWriteTimeout))
	return conn.Write([]byte{b})
}
