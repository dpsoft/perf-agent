package proctree

import (
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

const genRecSize = 16 // struct gen_rec: tgid, pad, start_ns

// parseGenRecords validates gen_query output for pid. Every record must name
// pid and the same leader start time; duplicates (one per thread) coalesce.
// No records means the process is gone. Anything truncated or contradictory
// is an error, never an answer.
func parseGenRecords(pid uint32, b []byte) (Gen, bool, error) {
	if len(b)%genRecSize != 0 {
		return Gen{}, false, fmt.Errorf("gen_query: %d bytes is not whole records", len(b))
	}
	if len(b) == 0 {
		return Gen{}, false, nil
	}
	var g Gen
	for off := 0; off < len(b); off += genRecSize {
		tgid := binary.NativeEndian.Uint32(b[off:])
		start := binary.NativeEndian.Uint64(b[off+8:])
		if tgid != pid {
			return Gen{}, false, fmt.Errorf("gen_query: record for tgid %d, asked for %d", tgid, pid)
		}
		if off == 0 {
			g = Gen{TGID: tgid, StartNS: start}
		} else if start != g.StartNS {
			return Gen{}, false, fmt.Errorf("gen_query: tgid %d reports start %d and %d", pid, g.StartNS, start)
		}
	}
	return g, true, nil
}

// pidfdAlive polls pidfd without waiting. Readable or hung up means the
// process has exited. A failed poll is an error, never "alive"; EINTR is
// retried a bounded number of times.
func pidfdAlive(pidfd int) (bool, error) {
	// poll ignores a negative descriptor and reports nothing ready, which
	// would read as "alive".
	if pidfd < 0 {
		return false, fmt.Errorf("poll pidfd: invalid descriptor %d", pidfd)
	}
	fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	for range 3 {
		n, err := unix.Poll(fds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("poll pidfd: %w", err)
		}
		if n == 0 {
			return true, nil
		}
		re := fds[0].Revents
		if re&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return false, fmt.Errorf("poll pidfd: revents %#x", re)
		}
		return false, nil // POLLIN or POLLHUP: exited
	}
	return false, fmt.Errorf("poll pidfd: interrupted 3 times")
}

// current answers which generation pid is right now and whether that exact
// generation is followed. The order is the proof:
//  1. a pidfd pins the process;
//  2. gen_query, bound to that pidfd, reads its generation from the kernel;
//  3. the exact key is looked up in followed;
//  4. last, the pidfd is polled: still alive means that, at the moment
//     between steps 3 and 4, this process was alive, was that generation,
//     and was a member.
//
// The process may exit right after; exit events and reconciliation cover
// that. An error never means "not followed".
func (kt *kernelTree) current(pid uint32) (Gen, bool, error) {
	pidfd, err := unix.PidfdOpen(int(pid), 0)
	if errors.Is(err, unix.ESRCH) {
		return Gen{}, false, nil
	}
	if err != nil {
		return Gen{}, false, fmt.Errorf("pidfd_open %d: %w", pid, err)
	}
	if pidfd, err = nonZeroFD(pidfd); err != nil {
		_ = unix.Close(0)
		return Gen{}, false, err
	}
	defer func() { _ = unix.Close(pidfd) }()

	raw, err := readTaskIterByPidfd(kt.objs.GenQuery, pidfd)
	if err != nil {
		return Gen{}, false, err
	}
	g, ok, err := parseGenRecords(pid, raw)
	if err != nil || !ok {
		return Gen{}, false, err
	}
	_, member, err := kt.lookup(g)
	if err != nil {
		return Gen{}, false, err
	}
	if kt.beforeFinalPoll != nil {
		kt.beforeFinalPoll()
	}
	alive, err := pidfdAlive(pidfd)
	if err != nil {
		return Gen{}, false, err
	}
	if !alive || !member {
		return Gen{}, false, nil
	}
	return g, true, nil
}

func pidfdOpenForTest(pid int) (int, error) { return unix.PidfdOpen(pid, 0) }

func closeFD(fd int) { _ = unix.Close(fd) }

// nonZeroFD returns fd unchanged unless it is 0, which the task iterator
// reads as "no filter": then it moves the descriptor to the lowest free slot
// above 0 and releases 0.
func nonZeroFD(fd int) (int, error) {
	if fd != 0 {
		return fd, nil
	}
	moved, err := unix.FcntlInt(0, unix.F_DUPFD_CLOEXEC, 1)
	if err != nil {
		return -1, fmt.Errorf("move pidfd off descriptor 0: %w", err)
	}
	_ = unix.Close(0)
	return moved, nil
}
