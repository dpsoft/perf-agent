package gpuprobe

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/proctree"
)

// The test binary doubles as a grant client. GO_GRANT_HELPER is
// "<mode>|<addr>"; see runGrantHelper.
const grantHelperEnv = "GO_GRANT_HELPER"

func TestMain(m *testing.M) {
	if v := os.Getenv(grantHelperEnv); v != "" {
		os.Exit(runGrantHelper(v))
	}
	os.Exit(m.Run())
}

var grantRequest = []byte{'G', 'R', 'A', 'N', 'T', '1', 0x01, 'A'}

func runGrantHelper(v string) int {
	mode, addr, _ := strings.Cut(v, "|")
	ask := func(c net.Conn, req []byte) string {
		if _, err := c.Write(req); err != nil {
			return "write-error"
		}
		var b [1]byte
		if n, _ := c.Read(b[:]); n == 1 {
			return string(b[:])
		}
		return "EOF"
	}
	waitStdin := func() { _, _ = io.Copy(io.Discard, os.Stdin) }
	switch {
	case mode == "child":
		c, err := net.FileConn(os.NewFile(3, "conn"))
		if err != nil {
			return 3
		}
		fmt.Println("reply=" + ask(c, grantRequest))
		return 0
	case mode == "ask":
		c, err := net.Dial("unix", addr)
		if err != nil {
			return 3
		}
		fmt.Println("reply=" + ask(c, grantRequest))
		waitStdin()
		return 0
	case mode == "ask2":
		for range 2 {
			c, err := net.Dial("unix", addr)
			if err != nil {
				return 3
			}
			fmt.Println("reply=" + ask(c, grantRequest))
			_ = c.Close()
		}
		waitStdin()
		return 0
	case mode == "enrollexit":
		// Connect to the enroll endpoint and exit without waiting.
		if _, err := net.Dial("unix", addr); err != nil {
			return 3
		}
		return 0
	case mode == "askexit":
		c, err := net.Dial("unix", addr)
		if err != nil {
			return 3
		}
		_, _ = c.Write(grantRequest)
		return 0
	case strings.HasPrefix(mode, "raw:"):
		req, err := hex.DecodeString(strings.TrimPrefix(mode, "raw:"))
		if err != nil {
			return 4
		}
		c, err := net.Dial("unix", addr)
		if err != nil {
			return 3
		}
		fmt.Println("reply=" + ask(c, req))
		return 0
	case mode == "handoff":
		// Connect, hand the socket to a child that sends the request, and
		// exit only after the child is done: the connector is this process.
		c, err := net.Dial("unix", addr)
		if err != nil {
			return 3
		}
		f, err := c.(*net.UnixConn).File()
		if err != nil {
			return 3
		}
		self, _ := os.Executable()
		cmd := exec.Command(self)
		cmd.Env = append(os.Environ(), grantHelperEnv+"=child|")
		cmd.ExtraFiles = []*os.File{f}
		cmd.Stdout = os.Stdout
		if err := cmd.Run(); err != nil {
			return 5
		}
		waitStdin()
		return 0
	}
	return 2
}

// grantClient is one helper process.
type grantClient struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *bufio.Scanner
}

func startGrantClient(t *testing.T, mode, addr string) *grantClient {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), grantHelperEnv+"="+mode+"|"+addr)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	c := &grantClient{cmd: cmd, stdin: stdin, out: bufio.NewScanner(stdout)}
	t.Cleanup(c.stop)
	return c
}

func (c *grantClient) pid() uint32 { return uint32(c.cmd.Process.Pid) } //nolint:gosec // a pid fits

// reply is the next reply line: "G", "D", "EOF" or "write-error".
func (c *grantClient) reply(t *testing.T) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		if c.out.Scan() {
			got <- strings.TrimPrefix(c.out.Text(), "reply=")
			return
		}
		got <- "no-output"
	}()
	select {
	case r := <-got:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("client never printed a reply")
		return ""
	}
}

// stop lets the client exit and reaps it.
func (c *grantClient) stop() {
	if c.cmd.ProcessState != nil {
		return
	}
	_ = c.stdin.Close()
	done := make(chan struct{})
	go func() { _ = c.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = c.cmd.Process.Kill()
		<-done
	}
}

// grantFollow is a FollowSource whose generations the test sets: a pid with
// no entry is not followed.
type grantFollow struct {
	mu   sync.Mutex
	gens map[uint32]uint64
}

func newGrantFollow() *grantFollow { return &grantFollow{gens: map[uint32]uint64{}} }

func (f *grantFollow) follow(pid uint32, start uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gens[pid] = start
}

func (f *grantFollow) Map() *ebpf.Map { return nil }
func (f *grantFollow) Current(pid uint32) (proctree.Gen, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.gens[pid]
	return proctree.Gen{TGID: pid, StartNS: s}, ok, nil
}
func (f *grantFollow) Subscribe(proctree.Subscriber) {}
func (f *grantFollow) Followed() ([]proctree.Gen, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]proctree.Gen, 0, len(f.gens))
	for p, s := range f.gens {
		out = append(out, proctree.Gen{TGID: p, StartNS: s})
	}
	return out, nil
}
func (f *grantFollow) CountFailure(proctree.Signal) {}

// followAll makes every pid followed at generation 1, for tests that do not
// know their clients' pids in advance.
type followAll struct{ grantFollow }

func (f *followAll) Current(pid uint32) (proctree.Gen, bool, error) {
	return proctree.Gen{TGID: pid, StartNS: 1}, true, nil
}

// grantRig is a grant listener over a real ledger and watcher.
type grantRig struct {
	addr   string
	ledger *gpuquota.Ledger
	watch  *gpuquota.Watcher
	l      *grantListener
	deaths chan gpuquota.Key
}

func newGrantRig(t *testing.T, follow FollowSource, limit gpuquota.Limit, capacity int, w grantWatcher) *grantRig {
	t.Helper()
	r := &grantRig{ledger: gpuquota.New(limit, capacity), deaths: make(chan gpuquota.Key, 64)}
	if w == nil {
		watch, err := gpuquota.NewWatcher(func(k gpuquota.Key) {
			r.ledger.Released(k)
			r.deaths <- k
		}, func(gpuquota.Key, error) {})
		require.NoError(t, err)
		watch.Want = r.ledger.WatchFor
		t.Cleanup(func() { _ = watch.Close() })
		r.watch = watch
		w = watch
	}
	// A distinct fake inode per rig, so parallel rigs never share a name.
	ino := uint64(time.Now().UnixNano())
	l, err := bindGrantListener(0, ino, follow, r.ledger, w)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.close() })
	r.l = l
	r.addr = l.address()
	return r
}

func (r *grantRig) snap() gpuquota.Report { return r.ledger.Snapshot(time.Now(), time.Minute) }

func TestGrantMalformedGetsEOF(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 4}, 16, nil)
	r.l.serve()
	for _, req := range []string{
		hex.EncodeToString([]byte("GRANT")),                                                // too short
		hex.EncodeToString([]byte{'G', 'R', 'A', 'N', 'X', '1', 1, 'A'}),                   // wrong magic
		hex.EncodeToString([]byte{'G', 'R', 'A', 'N', 'T', '1', 2, 'A'}),                   // wrong version
		hex.EncodeToString(append(append([]byte{}, grantRequest...), make([]byte, 57)...)), // 65 bytes
	} {
		c := startGrantClient(t, "raw:"+req, r.addr)
		require.Equal(t, "EOF", c.reply(t), "request %s", req)
	}
	require.Equal(t, 0, r.snap().Live)
	require.EqualValues(t, 4, r.l.snapshot().malformed)
}

func TestGrantUnfollowedPeerIsDroppedUncharged(t *testing.T) {
	r := newGrantRig(t, newGrantFollow(), gpuquota.Limit{Count: 4}, 16, nil)
	r.l.serve()
	c := startGrantClient(t, "ask", r.addr)
	require.Equal(t, "EOF", c.reply(t))
	s := r.snap()
	require.Zero(t, s.Live)
	require.Zero(t, s.Charged)
}

func TestGrantPeerExitedBeforeAcceptIsDroppedUncharged(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 4}, 16, nil)
	c := startGrantClient(t, "askexit", r.addr)
	require.NoError(t, c.cmd.Wait()) // exited and reaped before serving starts
	r.l.serve()
	require.Eventually(t, func() bool { return r.l.snapshot().dropped == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, r.snap().Live)
}

func TestGrantCountFourOfSixteen(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 4}, 64, nil)
	r.l.serve()
	var clients []*grantClient
	for range 16 {
		clients = append(clients, startGrantClient(t, "ask", r.addr))
	}
	got := map[string]int{}
	for _, c := range clients {
		got[c.reply(t)]++
	}
	require.Equal(t, map[string]int{"G": 4, "D": 12}, got)
	s := r.snap()
	require.Equal(t, 16, s.Live)
	require.Equal(t, 4, s.Charged)
	require.Equal(t, 16, r.watch.Len())
}

func TestGrantExecKeepsLifetime(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 4}, 16, nil)
	r.l.serve()
	c := startGrantClient(t, "ask2", r.addr)
	require.Equal(t, "G", c.reply(t))
	require.Equal(t, "G", c.reply(t), "the same lifetime gets its cached decision")
	s := r.snap()
	require.Equal(t, 1, s.Live)
	require.Equal(t, 1, s.Charged)
}

func TestGrantDeathReleases(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 1}, 16, nil)
	r.l.serve()
	c := startGrantClient(t, "ask", r.addr)
	require.Equal(t, "G", c.reply(t))
	c.stop()
	select {
	case k := <-r.deaths:
		require.Equal(t, c.pid(), k.TGID)
	case <-time.After(5 * time.Second):
		t.Fatal("no death")
	}
	require.Zero(t, r.snap().Charged)
}

func TestGrantPIDReuseDoesNotChargeTheNewOccupant(t *testing.T) {
	f := newGrantFollow()
	r := newGrantRig(t, f, gpuquota.Limit{Count: 1}, 16, nil)
	// The client's pid is only known once it starts; follow it at gen 1
	// before serving its queued request.
	c := startGrantClient(t, "ask", r.addr)
	f.follow(c.pid(), 1)
	r.l.serve()
	require.Equal(t, "G", c.reply(t))
	// The number now names another lifetime (gen 2) in the follow view; the
	// first one dies.
	f.follow(c.pid(), 2)
	c.stop()
	select {
	case k := <-r.deaths:
		require.Equal(t, gpuquota.Key{TGID: c.pid(), StartNS: 1}, k)
	case <-time.After(5 * time.Second):
		t.Fatal("no death")
	}
	s := r.snap()
	require.Zero(t, s.Live, "no candidate exists for the new occupant until it asks")
	require.Zero(t, s.Charged)
}

func TestGrantThrottledIsNotACandidate(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 64}, 64, nil)
	// The same bucket logic as production, scaled down so the test spawns 8
	// clients rather than 300.
	r.l.admit = newAdmission(nil, 5, 0, 1000, 0)
	r.l.serve()
	got := map[string]int{}
	for range 8 {
		got[startGrantClient(t, "ask", r.addr).reply(t)]++
	}
	require.Equal(t, map[string]int{"G": 5, "D": 3}, got)
	s := r.snap()
	require.Equal(t, 5, s.Live)
	require.EqualValues(t, 3, s.DeniedThrottled)
}

// failingWatcher refuses every Add with err, closing the fd as the real one
// does.
type failingWatcher struct{ err error }

func (w failingWatcher) Add(_ gpuquota.Key, fd int) error {
	_ = unix.Close(fd)
	return w.err
}

// openPidfds counts this process's pidfds.
func openPidfds(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	n := 0
	for _, e := range ents {
		if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && target == "anon_inode:[pidfd]" {
			n++
		}
	}
	return n
}

func TestServeEMFILEDeniesWithoutCharge(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 4}, 16, failingWatcher{err: unix.EMFILE})
	r.l.serve()
	before := openPidfds(t)
	c := startGrantClient(t, "ask", r.addr)
	require.Equal(t, "D", c.reply(t))
	s := r.snap()
	require.Zero(t, s.Live)
	require.Zero(t, s.Charged)
	require.EqualValues(t, 1, s.DeniedUnbound)
	c.stop() // os/exec holds its own pidfd for the child until it is reaped
	require.Eventually(t, func() bool { return openPidfds(t) == before }, 2*time.Second, 10*time.Millisecond,
		"the peer pidfd leaked")
}

func TestCapacityOneOverflowRetainsNoWatch(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 1}, 1, nil)
	r.l.serve()
	first := startGrantClient(t, "ask", r.addr)
	require.Equal(t, "G", first.reply(t))
	before := openPidfds(t)
	for range 10 {
		c := startGrantClient(t, "ask", r.addr)
		require.Equal(t, "D", c.reply(t))
		c.stop()
	}
	require.Equal(t, 1, r.watch.Len())
	require.Eventually(t, func() bool { return openPidfds(t) == before }, 2*time.Second, 10*time.Millisecond,
		"a refused request's pidfd leaked")
	require.EqualValues(t, 10, r.snap().DeniedLedgerFull)
}

// dyingWatcher reports the lifetime dead from inside Add, before it returns:
// the death arrives between registration and Attach.
type dyingWatcher struct{ ledger *gpuquota.Ledger }

func (w dyingWatcher) Add(k gpuquota.Key, fd int) error {
	_ = unix.Close(fd)
	w.ledger.Released(k)
	return nil
}

func TestForcedDeathBeforeAttachLeavesNoPhantom(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 4}, 16, failingWatcher{})
	r.l.watch = dyingWatcher{ledger: r.ledger}
	r.l.serve()
	c := startGrantClient(t, "ask", r.addr)
	require.Equal(t, "EOF", c.reply(t))
	s := r.snap()
	require.Zero(t, s.Live)
	require.Zero(t, s.Charged)
}

func TestGrantInheritedSocketFdChargesTheConnector(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 4}, 16, nil)
	r.l.serve()
	c := startGrantClient(t, "handoff", r.addr)
	require.Equal(t, "G", c.reply(t))
	c.stop() // the connector exits after its child
	select {
	case k := <-r.deaths:
		require.Equal(t, c.pid(), k.TGID, "the key is the connector's, not the writer's")
	case <-time.After(5 * time.Second):
		t.Fatal("the connector's death did not release it")
	}
}

func TestGrantQueuedDuringBarrierServedAfter(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 1}, 16, nil)
	a := startGrantClient(t, "ask", r.addr)
	b := startGrantClient(t, "ask", r.addr)
	time.Sleep(300 * time.Millisecond) // both connected and waiting in the backlog
	require.Zero(t, r.snap().Live, "nothing is decided before serve")
	r.l.serve()
	got := map[string]int{a.reply(t): 1}
	got[b.reply(t)]++
	require.Equal(t, map[string]int{"G": 1, "D": 1}, got)
}

func TestGrantAddressSpelling(t *testing.T) {
	require.Equal(t, "@perfagent-gpu-grant.v1.8.2.4242", grantAddressFor(unix.Mkdev(8, 2), 4242))
	require.Equal(t, "@perfagent-gpu-enroll.v1.8.2.4242", enrollAddressFor(unix.Mkdev(8, 2), 4242))
}

// flakyAccept fails the first n accepts with err, then accepts for real.
func flakyAccept(ln *net.UnixListener, n int, err error) func() (*net.UnixConn, error) {
	var mu sync.Mutex
	return func() (*net.UnixConn, error) {
		mu.Lock()
		if n > 0 {
			n--
			mu.Unlock()
			return nil, &net.OpError{Op: "accept", Net: "unix", Err: os.NewSyscallError("accept4", err)}
		}
		mu.Unlock()
		return ln.AcceptUnix()
	}
}

// Running out of descriptors at accept is temporary: the listener backs off
// and keeps serving, instead of leaving every later worker to time out in
// its own cuInit for the rest of the run.
func TestGrantListenerSurvivesAcceptExhaustion(t *testing.T) {
	r := newGrantRig(t, &followAll{}, gpuquota.Limit{Count: 4}, 16, nil)
	r.l.accept = flakyAccept(r.l.ln, 3, unix.EMFILE)
	r.l.serve()
	c := startGrantClient(t, "ask", r.addr)
	require.Equal(t, "G", c.reply(t))
	require.EqualValues(t, 3, r.l.snapshot().acceptRetries)
}

func TestEnrollListenerSurvivesAcceptExhaustion(t *testing.T) {
	shim := selfExe(t)
	reg := testRegistry(t, newFakeRegistrar(), 8)
	l, err := buildEnrollListener(Config{ShimPath: shim}, reg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.close() })
	l.accept = flakyAccept(l.ln, 2, unix.ENFILE)
	l.start()
	require.Equal(t, byte(enrollReplyOK), dialEnroll(t, shim))
	require.EqualValues(t, 2, l.snapshot().acceptRetries)
}
