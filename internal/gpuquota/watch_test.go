package gpuquota

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dpsoft/perf-agent/internal/pidfd"
	"golang.org/x/sys/unix"
)

// events collects the watcher's callbacks.
type events struct {
	mu     sync.Mutex
	deaths []Key
	errs   []Key
	died   chan Key
	erred  chan Key
}

func newEvents() *events {
	return &events{died: make(chan Key, 16), erred: make(chan Key, 16)}
}

func (e *events) onDeath(k Key) {
	e.mu.Lock()
	e.deaths = append(e.deaths, k)
	e.mu.Unlock()
	e.died <- k
}

func (e *events) onError(k Key, _ error) {
	e.mu.Lock()
	e.errs = append(e.errs, k)
	e.mu.Unlock()
	e.erred <- k
}

func (e *events) counts() (deaths, errs int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.deaths), len(e.errs)
}

func startChild(t *testing.T, name string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd
}

func newTestWatcher(t *testing.T, e *events) *Watcher {
	t.Helper()
	w, err := NewWatcher(e.onDeath, e.onError)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func TestWatcherReportsChildDeathOnce(t *testing.T) {
	e := newEvents()
	w := newTestWatcher(t, e)
	cmd := startChild(t, "sleep", "60")
	fd, err := pidfd.Open(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	k := Key{TGID: uint32(cmd.Process.Pid), StartNS: 1}
	if err := w.Add(k, fd); err != nil {
		t.Fatal(err)
	}
	select {
	case <-e.died:
		t.Fatal("death reported for a live process")
	case <-time.After(200 * time.Millisecond):
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	select {
	case got := <-e.died:
		if got != k {
			t.Fatalf("death of %v, want %v", got, k)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no death reported")
	}
	time.Sleep(200 * time.Millisecond)
	if d, errs := e.counts(); d != 1 || errs != 0 {
		t.Fatalf("deaths=%d errors=%d, want 1 0", d, errs)
	}
	if n := w.Len(); n != 0 {
		t.Fatalf("watcher still holds %d entries", n)
	}
}

func TestWatcherNeverReportsDeathOnError(t *testing.T) {
	e := newEvents()
	w := newTestWatcher(t, e)
	cmd := startChild(t, "sleep", "60")
	fd, err := pidfd.Open(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the pidfd's file description alive (so epoll still watches it),
	// then put /dev/null under the fd number the watcher owns: when the
	// process dies the event fires, and the confirmation read finds a
	// descriptor that is not a pidfd.
	keep, err := unix.Dup(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(keep) }()
	k := Key{TGID: uint32(cmd.Process.Pid), StartNS: 1}
	if err := w.Add(k, fd); err != nil {
		t.Fatal(err)
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Dup2(int(null.Fd()), fd); err != nil {
		t.Fatal(err)
	}
	_ = null.Close()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	select {
	case <-e.erred:
	case <-e.died:
		t.Fatal("an unconfirmed event was reported as death")
	case <-time.After(5 * time.Second):
		t.Fatal("no error reported")
	}
	time.Sleep(200 * time.Millisecond)
	if d, _ := e.counts(); d != 0 {
		t.Fatalf("deaths=%d, want 0", d)
	}
	if n := w.Len(); n != 1 {
		t.Fatalf("watcher holds %d entries, want the erroring one kept", n)
	}
}

func TestWatcherLeaderExitBeforeThreads(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "leader_exit")
	if out, err := exec.Command("cc", "-pthread", "-o", bin, "testdata/leader_exit.c").CombinedOutput(); err != nil {
		t.Skipf("no C compiler for the helper: %v: %s", err, out)
	}
	e := newEvents()
	w := newTestWatcher(t, e)
	cmd := exec.Command(bin, strconv.Itoa(1500))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-waited })
	fd, err := pidfd.Open(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	k := Key{TGID: uint32(cmd.Process.Pid), StartNS: 1}
	if err := w.Add(k, fd); err != nil {
		t.Fatal(err)
	}
	// The leader has exited by now; the thread lives on for 1.5 s.
	select {
	case <-e.died:
		t.Fatal("death reported while a thread of the group is still running")
	case <-time.After(700 * time.Millisecond):
	}
	select {
	case <-e.died:
	case <-time.After(10 * time.Second):
		t.Fatal("no death after the last thread exited")
	}
}

func TestWatcherCloseClosesFds(t *testing.T) {
	e := newEvents()
	w, err := NewWatcher(e.onDeath, e.onError)
	if err != nil {
		t.Fatal(err)
	}
	cmd := startChild(t, "sleep", "60")
	fd, err := pidfd.Open(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Add(Key{TGID: 1, StartNS: 1}, fd); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil {
		t.Fatalf("fd %d still open after Close", fd)
	}
	if err := w.Add(Key{TGID: 2, StartNS: 1}, -1); err == nil {
		t.Fatal("Add after Close succeeded")
	}
}

func TestWatcherRefusesAKeyTheLedgerDoesNotWant(t *testing.T) {
	e := newEvents()
	w := newTestWatcher(t, e)
	l := New(Limit{Count: 1}, 4)
	w.Want = l.WatchFor
	cmd := startChild(t, "sleep", "60")
	fd, err := pidfd.Open(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Add(Key{TGID: 9, StartNS: 9}, fd); err == nil {
		t.Fatal("a watch was added for a key with no ledger record")
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil {
		t.Fatal("a refused fd was left open")
	}
	if w.Len() != 0 {
		t.Fatal("a refused key is held")
	}
}
