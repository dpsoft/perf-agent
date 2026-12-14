// Package pidfd names processes by pidfd: the peer of a unix socket, a
// process opened by number, its thread-group ID, and whether it has exited.
//
// A pidfd refers to one process for as long as it is held, even after the
// number is reused, which is what lets a caller tie a socket request to one
// process lifetime. Every function here reports an error instead of guessing:
// in particular, Exited never says "exited" for a descriptor it cannot
// confirm is a pidfd that polled readable.
package pidfd

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var (
	// ErrExited means the pidfd's process has exited and been reaped; its
	// fdinfo reads "Pid: -1".
	ErrExited = errors.New("pidfd: process has exited")
	// ErrMalformed means fdinfo had no usable Pid line.
	ErrMalformed = errors.New("pidfd: malformed fdinfo")
)

// Peer returns a pidfd for the process that connected conn, taken by the
// kernel at connect(2) (SO_PEERPIDFD, Linux 6.5+). The caller owns the fd.
func Peer(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return -1, err
	}
	fd := -1
	var serr error
	if err := raw.Control(func(s uintptr) {
		fd, serr = unix.GetsockoptInt(int(s), unix.SOL_SOCKET, unix.SO_PEERPIDFD)
	}); err != nil {
		return -1, err
	}
	if serr != nil {
		return -1, fmt.Errorf("SO_PEERPIDFD: %w", serr)
	}
	return fd, nil
}

// Open returns a pidfd for pid. It never asks for a thread pidfd, so the fd
// signals when the whole thread group has exited.
func Open(pid int) (int, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return -1, fmt.Errorf("pidfd_open(%d): %w", pid, err)
	}
	return fd, nil
}

// TGID is the process ID fd names, from /proc/self/fdinfo. ErrExited when it
// reads -1, ErrMalformed for anything that is not a positive number.
func TGID(fd int) (int, error) {
	b, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(fd))
	if err != nil {
		return 0, err
	}
	return parseFdinfoPid(string(b))
}

func parseFdinfoPid(s string) (int, error) {
	for line := range strings.SplitSeq(s, "\n") {
		v, ok := strings.CutPrefix(line, "Pid:")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		switch {
		case err != nil:
			return 0, fmt.Errorf("%w: Pid %q", ErrMalformed, strings.TrimSpace(v))
		case n == -1:
			return 0, ErrExited
		case n <= 0:
			return 0, fmt.Errorf("%w: Pid %d", ErrMalformed, n)
		}
		return n, nil
	}
	return 0, fmt.Errorf("%w: no Pid line", ErrMalformed)
}

// IsLeader reports whether pid is a thread-group leader (Tgid == pid).
func IsLeader(pid int) (bool, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "Tgid:"); ok {
			tgid, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return false, fmt.Errorf("status Tgid %q: %w", v, err)
			}
			return tgid == pid, nil
		}
	}
	return false, errors.New("status has no Tgid line")
}

// isPidfd reports whether fd is a pidfd, by the anon inode it links to.
func isPidfd(fd int) (bool, error) {
	target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return false, err
	}
	return target == "anon_inode:[pidfd]", nil
}

// Exited reports whether fd's process has exited. Only a readable pidfd is
// "exited"; a descriptor that is not a pidfd, POLLNVAL, POLLERR and poll
// errors return false with an error, never true.
func Exited(fd int) (bool, error) {
	ok, err := isPidfd(fd)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("fd %d is not a pidfd", fd)
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // an fd fits in int32
	for {
		n, err := unix.Poll(fds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("poll pidfd: %w", err)
		}
		if n == 0 {
			return false, nil
		}
		re := fds[0].Revents
		if re&(unix.POLLNVAL|unix.POLLERR) != 0 {
			return false, fmt.Errorf("poll pidfd: revents %#x", re)
		}
		return re&unix.POLLIN != 0, nil
	}
}

// Probe exercises every operation quota mode depends on and names the first
// that fails: SO_PEERPIDFD, fdinfo parsing, pidfd_open, and poll.
func Probe() error {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("socketpair: %w", err)
	}
	f := os.NewFile(uintptr(pair[0]), "probe")
	defer func() { _ = f.Close() }()
	defer func() { _ = unix.Close(pair[1]) }()
	c, err := net.FileConn(f)
	if err != nil {
		return fmt.Errorf("socketpair conn: %w", err)
	}
	defer func() { _ = c.Close() }()
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return errors.New("socketpair conn is not a unix conn")
	}
	peer, err := Peer(uc)
	if err != nil {
		return fmt.Errorf("SO_PEERPIDFD: %w", err)
	}
	defer func() { _ = unix.Close(peer) }()
	if got, err := TGID(peer); err != nil || got != os.Getpid() {
		return fmt.Errorf("fdinfo Pid: got %d, %v; want %d", got, err, os.Getpid())
	}

	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("probe child: %w", err)
	}
	fd, err := Open(cmd.Process.Pid)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("pidfd_open: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	if exited, err := Exited(fd); err != nil || exited {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("poll live pidfd: exited=%v, %v", exited, err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if exited, err := Exited(fd); err != nil || !exited {
		return fmt.Errorf("poll dead pidfd: exited=%v, %v", exited, err)
	}
	if _, err := TGID(fd); !errors.Is(err, ErrExited) {
		return fmt.Errorf("fdinfo Pid after exit: %v", err)
	}
	return nil
}
