package cpu

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/dpsoft/perf-agent/metrics"
)

type openCall struct {
	cpu     int
	config  uint64
	groupFD int
}

// fakePerf hands out file descriptors, fails the opens it is told to, and
// records what was opened and closed.
type fakePerf struct {
	next   int
	fail   map[[2]uint64]error // (config, cpu) -> error
	calls  []openCall
	open   map[int]bool
	closed []int
}

func newFakePerf() *fakePerf {
	return &fakePerf{next: 100, fail: map[[2]uint64]error{}, open: map[int]bool{}}
}

func (f *fakePerf) openFn(cpu int, config uint64, groupFD int) (int, error) {
	f.calls = append(f.calls, openCall{cpu, config, groupFD})
	if err := f.fail[[2]uint64{config, uint64(cpu)}]; err != nil {
		return -1, err
	}
	f.next++
	f.open[f.next] = true
	return f.next, nil
}

func (f *fakePerf) closeFn(fd int) error {
	f.closed = append(f.closed, fd)
	delete(f.open, fd)
	return nil
}

func TestOpenGroupsLeaderFailureMakesAllUnavailable(t *testing.T) {
	f := newFakePerf()
	f.fail[[2]uint64{unix.PERF_COUNT_HW_CPU_CYCLES, 1}] = unix.ENOENT

	h, avail := openGroups([]int{0, 1, 2}, f.openFn, f.closeFn)

	if h != nil {
		t.Fatalf("got a group set with no leader on CPU 1")
	}
	for _, a := range avail {
		if a.Present || a.Reason == "" {
			t.Errorf("%s: present=%v reason=%q, want unavailable with a reason", a.Name, a.Present, a.Reason)
		}
	}
	if len(f.open) != 0 {
		t.Errorf("fds left open: %v", f.open)
	}
}

func TestOpenGroupsMemberFailureIsPerEvent(t *testing.T) {
	f := newFakePerf()
	f.fail[[2]uint64{unix.PERF_COUNT_HW_BRANCH_MISSES, 1}] = unix.EOPNOTSUPP

	h, avail := openGroups([]int{0, 1, 2}, f.openFn, f.closeFn)
	if h == nil {
		t.Fatal("no group set")
	}
	defer func() { _ = h.Close() }()

	want := []metrics.EventAvail{
		{Name: "cycles", Present: true},
		{Name: "instructions", Present: true},
		{Name: "cache_misses", Present: true},
		{Name: "branch_misses", Reason: unix.EOPNOTSUPP.Error()},
	}
	if !slices.Equal(avail[:], want) {
		t.Errorf("avail = %+v\nwant %+v", avail, want)
	}
	if got := h.Mask(); got != 0b0111 {
		t.Errorf("mask = %04b, want 0111", got)
	}
	for cpu, fd := range h.fds[3] {
		if fd != -1 {
			t.Errorf("branch misses fd on CPU %d = %d, want none", cpu, fd)
		}
	}
	// The branch-miss counters opened on CPUs 0 and 2 before CPU 1 failed
	// were closed again: an event is present on every CPU or on none.
	var branchFDs int
	for _, c := range f.calls {
		if c.config == unix.PERF_COUNT_HW_BRANCH_MISSES && c.cpu != 1 {
			branchFDs++
		}
	}
	if len(f.closed) != branchFDs {
		t.Errorf("closed %v, want the %d branch-miss fds opened before the failure", f.closed, branchFDs)
	}
}

func TestOpenGroupsMembersJoinTheLeader(t *testing.T) {
	f := newFakePerf()
	h, _ := openGroups([]int{0, 3}, f.openFn, f.closeFn)
	if h == nil {
		t.Fatal("no group set")
	}
	defer func() { _ = h.Close() }()

	leader := map[int]int{}
	for _, c := range f.calls {
		if c.config == unix.PERF_COUNT_HW_CPU_CYCLES {
			if c.groupFD != -1 {
				t.Errorf("cycles on CPU %d opened in group %d, want its own group", c.cpu, c.groupFD)
			}
			leader[c.cpu] = h.fds[0][slices.Index(h.cpus, c.cpu)]
			continue
		}
		if c.groupFD != leader[c.cpu] {
			t.Errorf("event %d on CPU %d joined group %d, want the CPU's cycles fd %d", c.config, c.cpu, c.groupFD, leader[c.cpu])
		}
	}
	if got := h.Mask(); got != 0b1111 {
		t.Errorf("mask = %04b, want 1111", got)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if len(f.open) != 0 {
		t.Errorf("fds left open after Close: %v", f.open)
	}
}

