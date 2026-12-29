package cpu

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"

	"github.com/dpsoft/perf-agent/metrics"
)

// hwEvents are the events of each CPU's perf group, in the order of
// bpf/pmu_delta.h. The first is the group leader.
var hwEvents = [pmuNrEvents]struct {
	name   string
	config uint64
}{
	{"cycles", unix.PERF_COUNT_HW_CPU_CYCLES},
	{"instructions", unix.PERF_COUNT_HW_INSTRUCTIONS},
	{"cache_misses", unix.PERF_COUNT_HW_CACHE_MISSES},
	{"branch_misses", unix.PERF_COUNT_HW_BRANCH_MISSES},
}

// pmuNrEvents is PMU_NR_EVENTS in bpf/pmu_delta.h.
const pmuNrEvents = 4

// HardwarePerfEvents is one perf group per CPU: cycles leads, and the
// other events present are members, so all of them are scheduled onto the
// PMU together and share their enabled and running time.
type HardwarePerfEvents struct {
	cpus    []int
	fds     [pmuNrEvents][]int // fds[event][i] is the event on cpus[i]; -1 when absent
	closeFD func(int) error
}

// NewHardwarePerfEvents opens a perf group on every CPU in cpus. It
// returns nil when no group could be opened; avail says, per event, whether
// it is counted and why not.
func NewHardwarePerfEvents(cpus []int) (*HardwarePerfEvents, [pmuNrEvents]metrics.EventAvail) {
	return openGroups(cpus, openHWCounter, unix.Close)
}

// openGroups opens the groups with open and close. An event is present on
// every CPU or on none, so every CPU's slices are measured by the same
// events: a member that fails on one CPU is closed on all of them and
// reported unavailable with its error. A leader that fails anywhere leaves
// nothing to group, and every event is unavailable.
func openGroups(cpus []int, open func(cpu int, config uint64, groupFD int) (int, error), closeFD func(int) error) (*HardwarePerfEvents, [pmuNrEvents]metrics.EventAvail) {
	var avail [pmuNrEvents]metrics.EventAvail
	for i, ev := range hwEvents {
		avail[i].Name = ev.name
	}
	h := &HardwarePerfEvents{cpus: cpus, closeFD: closeFD}
	for i := range h.fds {
		h.fds[i] = make([]int, len(cpus))
		for j := range h.fds[i] {
			h.fds[i][j] = -1
		}
	}

	if err := h.openEvent(0, open); err != nil {
		for i := range avail {
			avail[i].Reason = "cycles, the group leader, cannot be counted: " + reason(err)
		}
		avail[0].Reason = reason(err)
		return nil, avail
	}
	avail[0].Present = true
	for e := 1; e < pmuNrEvents; e++ {
		if err := h.openEvent(e, open); err != nil {
			avail[e].Reason = reason(err)
			continue
		}
		avail[e].Present = true
	}
	return h, avail
}

// openEvent opens event e on every CPU, members joining the CPU's leader.
// On a failure it closes what it opened of e.
func (h *HardwarePerfEvents) openEvent(e int, open func(cpu int, config uint64, groupFD int) (int, error)) error {
	for i, cpu := range h.cpus {
		group := -1
		if e > 0 {
			group = h.fds[0][i]
		}
		fd, err := open(cpu, hwEvents[e].config, group)
		if err != nil {
			_ = h.closeEvent(e) // the open error is the one to report
			return fmt.Errorf("CPU %d: %w", cpu, err)
		}
		h.fds[e][i] = fd
	}
	return nil
}

func (h *HardwarePerfEvents) closeEvent(e int) error {
	var errs []error
	for i, fd := range h.fds[e] {
		if fd >= 0 {
			errs = append(errs, h.closeFD(fd))
			h.fds[e][i] = -1
		}
	}
	return errors.Join(errs...)
}

// reason is err's errno text when it has one: the part an operator can
// look up, without the call chain around it.
func reason(err error) string {
	if errno, ok := errors.AsType[unix.Errno](err); ok {
		return errno.Error()
	}
	return err.Error()
}

// openHWCounter opens one hardware counter on cpu, in groupFD's group or,
// with -1, as a group leader.
func openHWCounter(cpu int, config uint64, groupFD int) (int, error) {
	attr := unix.PerfEventAttr{
		Type:   unix.PERF_TYPE_HARDWARE,
		Size:   uint32(unsafe.Sizeof(unix.PerfEventAttr{})),
		Config: config,
	}
	fd, err := unix.PerfEventOpen(&attr, -1, cpu, groupFD, unix.PERF_FLAG_FD_CLOEXEC)
	if err != nil {
		return -1, os.NewSyscallError("perf_event_open", err)
	}
	return fd, nil
}

// Mask is the set of events present, bit i for hwEvents[i].
func (h *HardwarePerfEvents) Mask() uint32 {
	var m uint32
	for e := range h.fds {
		if len(h.fds[e]) > 0 && h.fds[e][0] >= 0 {
			m |= 1 << e
		}
	}
	return m
}

// AttachToMaps puts each present event's fds into its PERF_EVENT_ARRAY,
// readers[e] for hwEvents[e].
func (h *HardwarePerfEvents) AttachToMaps(readers [pmuNrEvents]*ebpf.Map) error {
	for e := range h.fds {
		for i, fd := range h.fds[e] {
			if fd < 0 {
				continue
			}
			if err := readers[e].Update(uint32(h.cpus[i]), uint32(fd), ebpf.UpdateAny); err != nil {
				return fmt.Errorf("attach %s on CPU %d: %w", hwEvents[e].name, h.cpus[i], err)
			}
		}
	}
	return nil
}

// EnableInBPF writes the mask of present events to hw_counters_enabled,
// which turns counting on.
func (h *HardwarePerfEvents) EnableInBPF(enabledMap *ebpf.Map) error {
	return enabledMap.Update(uint32(0), h.Mask(), ebpf.UpdateAny)
}

// Close closes every fd, members before their leaders. Closing twice is
// harmless.
func (h *HardwarePerfEvents) Close() error {
	var errs []error
	for e := pmuNrEvents - 1; e >= 0; e-- {
		errs = append(errs, h.closeEvent(e))
	}
	return errors.Join(errs...)
}
