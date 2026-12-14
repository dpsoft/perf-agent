package gpuquota

import (
	"errors"
	"fmt"
	"sync"

	"github.com/dpsoft/perf-agent/internal/pidfd"
	"golang.org/x/sys/unix"
)

// Watcher reports the death of watched lifetimes, one epoll set and one
// goroutine for all of them.
//
// Only confirmed death is death: an event counts only when the pidfd is
// readable and pidfd.Exited confirms it. An error, a hang-up without
// readability, or a confirmation that fails is reported through onError and
// the entry is kept, because a lifetime that cannot be observed dying must
// stay charged rather than free its slot early.
//
// Each fd is armed one-shot, so an entry that keeps erroring cannot spin the
// loop; it is reported once and stays held.
type Watcher struct {
	// Want, when set, is consulted by Add: a key it does not want is
	// refused and its fd closed, so no watch exists outside a ledger record.
	Want func(Key) bool

	onDeath func(Key)
	onError func(Key, error)

	epfd int
	wake int // eventfd that stops the loop

	mu     sync.Mutex
	byFD   map[int32]Key
	fds    map[Key]int
	closed bool
	done   chan struct{}
}

var errWatcherClosed = errors.New("gpuquota: watcher closed")

// NewWatcher starts the watcher. onDeath and onError run on its goroutine.
func NewWatcher(onDeath func(Key), onError func(Key, error)) (*Watcher, error) {
	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("epoll_create1: %w", err)
	}
	wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		_ = unix.Close(epfd)
		return nil, fmt.Errorf("eventfd: %w", err)
	}
	ev := unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(wake)} //nolint:gosec // an fd fits in int32
	if err := unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, wake, &ev); err != nil {
		_ = unix.Close(wake)
		_ = unix.Close(epfd)
		return nil, fmt.Errorf("epoll_ctl wake: %w", err)
	}
	w := &Watcher{
		onDeath: onDeath,
		onError: onError,
		epfd:    epfd,
		wake:    wake,
		byFD:    map[int32]Key{},
		fds:     map[Key]int{},
		done:    make(chan struct{}),
	}
	go w.loop()
	return w, nil
}

// Add watches k through fd, which the watcher owns from then on, success or
// failure: on any error fd is closed.
func (w *Watcher) Add(k Key, fd int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		closeFD(fd)
		return errWatcherClosed
	}
	if w.Want != nil && !w.Want(k) {
		closeFD(fd)
		return fmt.Errorf("gpuquota: no ledger record wants a watch on %v", k)
	}
	if _, dup := w.fds[k]; dup {
		closeFD(fd)
		return fmt.Errorf("gpuquota: %v is already watched", k)
	}
	ev := unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLONESHOT, Fd: int32(fd)} //nolint:gosec // an fd fits in int32
	if err := unix.EpollCtl(w.epfd, unix.EPOLL_CTL_ADD, fd, &ev); err != nil {
		closeFD(fd)
		return fmt.Errorf("epoll_ctl add: %w", err)
	}
	w.byFD[int32(fd)] = k //nolint:gosec // an fd fits in int32
	w.fds[k] = fd
	return nil
}

// Len is the number of entries held.
func (w *Watcher) Len() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.fds)
}

// Close stops the loop and closes every fd. It reports no deaths.
func (w *Watcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.mu.Unlock()

	var one [8]byte
	one[0] = 1
	_, _ = unix.Write(w.wake, one[:])
	<-w.done

	w.mu.Lock()
	defer w.mu.Unlock()
	for k, fd := range w.fds {
		closeFD(fd)
		delete(w.fds, k)
	}
	clear(w.byFD)
	return errors.Join(unix.Close(w.wake), unix.Close(w.epfd))
}

func (w *Watcher) loop() {
	defer close(w.done)
	events := make([]unix.EpollEvent, 64)
	for {
		n, err := unix.EpollWait(w.epfd, events, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return
		}
		for i := range n {
			ev := events[i]
			if int(ev.Fd) == w.wake {
				return
			}
			w.handle(ev)
		}
	}
}

func (w *Watcher) handle(ev unix.EpollEvent) {
	w.mu.Lock()
	k, ok := w.byFD[ev.Fd]
	w.mu.Unlock()
	if !ok {
		return
	}
	fd := int(ev.Fd)
	if ev.Events&unix.EPOLLIN == 0 {
		w.onError(k, fmt.Errorf("pidfd event %#x without readability", ev.Events))
		return // one-shot: stays held, disarmed
	}
	exited, err := pidfd.Exited(fd)
	switch {
	case err != nil:
		w.onError(k, fmt.Errorf("confirm death: %w", err))
	case !exited:
		// Readable but not exited cannot happen for a pidfd; re-arm rather
		// than guess.
		re := unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLONESHOT, Fd: ev.Fd}
		if err := unix.EpollCtl(w.epfd, unix.EPOLL_CTL_MOD, fd, &re); err != nil {
			w.onError(k, fmt.Errorf("re-arm: %w", err))
		}
	default:
		w.mu.Lock()
		delete(w.byFD, ev.Fd)
		delete(w.fds, k)
		_ = unix.EpollCtl(w.epfd, unix.EPOLL_CTL_DEL, fd, nil)
		closeFD(fd)
		w.mu.Unlock()
		w.onDeath(k)
	}
}

func closeFD(fd int) {
	if fd >= 0 {
		_ = unix.Close(fd)
	}
}
