package pidfd

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// helperEnv makes the test binary act as a peer: it connects to the abstract
// address named by the value, writes one byte, and waits for stdin to close.
const helperEnv = "GO_PIDFD_HELPER_CONNECT"

func TestMain(m *testing.M) {
	if addr := os.Getenv(helperEnv); addr != "" {
		c, err := net.Dial("unix", addr)
		if err != nil {
			os.Exit(3)
		}
		_, _ = c.Write([]byte{1})
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func startSleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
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

func TestPeerNamesTheConnectingProcess(t *testing.T) {
	addr := "@pidfd-test-" + time.Now().Format("150405.000000000")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), helperEnv+"="+addr)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()

	_ = ln.SetDeadline(time.Now().Add(10 * time.Second))
	conn, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	fd, err := Peer(conn)
	if err != nil {
		t.Fatalf("Peer: %v", err)
	}
	defer func() { _ = unix.Close(fd) }()
	got, err := TGID(fd)
	if err != nil {
		t.Fatalf("TGID: %v", err)
	}
	if got != cmd.Process.Pid {
		t.Fatalf("TGID = %d, want %d", got, cmd.Process.Pid)
	}
}

func TestTGIDReadsMinusOneAfterReap(t *testing.T) {
	cmd := startSleeper(t)
	fd, err := Open(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	if _, err := TGID(fd); !errors.Is(err, ErrExited) {
		t.Fatalf("TGID after reap: err = %v, want ErrExited", err)
	}
	exited, err := Exited(fd)
	if err != nil || !exited {
		t.Fatalf("Exited after reap = (%v, %v), want (true, nil)", exited, err)
	}
}

func TestExitedIsFalseWhileAlive(t *testing.T) {
	cmd := startSleeper(t)
	fd, err := Open(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	exited, err := Exited(fd)
	if err != nil || exited {
		t.Fatalf("Exited while alive = (%v, %v), want (false, nil)", exited, err)
	}
	leader, err := IsLeader(cmd.Process.Pid)
	if err != nil || !leader {
		t.Fatalf("IsLeader = (%v, %v), want (true, nil)", leader, err)
	}
}

func TestExitedNeverReportsDeathForABadFd(t *testing.T) {
	cmd := startSleeper(t)
	fd, err := Open(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(fd)
	if exited, err := Exited(fd); exited || err == nil {
		t.Fatalf("Exited(closed fd) = (%v, %v), want (false, error)", exited, err)
	}

	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	if exited, err := Exited(int(null.Fd())); exited || err == nil {
		t.Fatalf("Exited(/dev/null) = (%v, %v), want (false, error)", exited, err)
	}
}

func TestTGIDRejectsMalformedFdinfo(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     int
		err      error
	}{
		{"ok", "pos:\t0\nflags:\t02000002\nPid:\t42\nNSpid:\t42\n", 42, nil},
		{"exited", "pos:\t0\nPid:\t-1\n", 0, ErrExited},
		{"zero", "Pid:\t0\n", 0, ErrMalformed},
		{"text", "Pid:\tx\n", 0, ErrMalformed},
		{"missing", "pos:\t0\nflags:\t02\n", 0, ErrMalformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseFdinfoPid(tc.in)
			if !errors.Is(err, tc.err) || (tc.err == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if got != tc.want {
				t.Fatalf("pid = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestProbeSucceedsHere(t *testing.T) {
	if err := Probe(); err != nil {
		t.Fatalf("Probe: %v", err)
	}
}
