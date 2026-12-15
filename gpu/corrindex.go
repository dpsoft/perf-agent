package gpu

import (
	"slices"
	"strconv"
)

// corrIndex maps a correlation to its slot in LaunchCache's entry slab.
//
// Vendors hand out correlation values counting up per process, so most
// lookups need no hash at all: each (backend, pid) gets a window, a ring of
// slots indexed by value minus the oldest live value. A launch whose value
// cannot go in a window -- not canonical decimal, below the window's oldest
// live value, or so far ahead that the window would be mostly empty -- is
// kept in a map instead. A correlation is in exactly one of the two.
//
// A window stays dense: it spends at most windowSparseFactor slots per live
// value as it grows, gives slots back as its values are evicted, and when
// the values left are too far apart to shrink around, it moves them into the
// map and goes away. Its memory therefore follows its live values, as the
// map's does, not the span of values a process has used.
type corrIndex struct {
	byPID    map[uint32][]*corrWindow
	last     *corrWindow
	fallback map[CorrelationID]int32
}

// maxWindowSlots bounds one process's window: a value further than this past
// the oldest live value of its process goes to the map instead.
const maxWindowSlots = 1 << 20

const initialWindowSlots = 64

// windowSparseFactor is how many slots a window may spend per live value.
const windowSparseFactor = 16

// windowLimit is the most slots a window may grow to while holding n values.
func windowLimit(n int) int {
	return max(initialWindowSlots, windowSparseFactor*n)
}

// corrWindow holds one process's live correlations, as slab indexes plus
// one (zero is an empty slot), from base onward.
type corrWindow struct {
	backend GPUBackendID
	pid     uint32
	base    uint64
	head    int
	count   int
	// end is one past the highest offset from base ever set since the
	// window was last emptied, shrunk or advanced past it: every live value
	// is below base+end.
	end   int
	slots []int32
}

func newCorrIndex() corrIndex {
	return corrIndex{byPID: map[uint32][]*corrWindow{}, fallback: map[CorrelationID]int32{}}
}

// canonicalValue parses v as a decimal correlation value, accepting only the
// one spelling strconv.FormatUint produces for it: two spellings of one
// number are two correlations, and must not share a slot.
func canonicalValue(v string) (uint64, bool) {
	if len(v) == 0 || len(v) > 20 || (v[0] == '0' && len(v) > 1) {
		return 0, false
	}
	var n uint64
	for i := range len(v) {
		d := v[i] - '0'
		if d > 9 {
			return 0, false
		}
		if n > (^uint64(0)-uint64(d))/10 {
			return 0, false
		}
		n = n*10 + uint64(d)
	}
	return n, true
}

func (x *corrIndex) window(id CorrelationID) *corrWindow {
	if w := x.last; w != nil && w.pid == id.PID && w.backend == id.Backend {
		return w
	}
	for _, w := range x.byPID[id.PID] {
		if w.backend == id.Backend {
			x.last = w
			return w
		}
	}
	return nil
}

func (x *corrIndex) get(id CorrelationID) (int32, bool) {
	if v, ok := canonicalValue(id.Value); ok {
		if w := x.window(id); w != nil {
			if s, ok := w.get(v); ok {
				return s, true
			}
		}
	}
	if len(x.fallback) == 0 {
		return 0, false
	}
	s, ok := x.fallback[id]
	return s, ok
}

// set records slot for id, which must not be in the index.
func (x *corrIndex) set(id CorrelationID, slot int32) {
	if v, ok := canonicalValue(id.Value); ok {
		w := x.window(id)
		if w == nil {
			w = &corrWindow{backend: id.Backend, pid: id.PID}
			x.byPID[id.PID] = append(x.byPID[id.PID], w)
			x.last = w
		}
		if w.set(v, slot) {
			return
		}
		if w.count == 0 {
			x.drop(w)
		}
	}
	x.fallback[id] = slot
}

// del removes id, which must be in the index.
func (x *corrIndex) del(id CorrelationID) {
	if v, ok := canonicalValue(id.Value); ok {
		if w := x.window(id); w != nil && w.del(v) {
			switch {
			case w.count == 0:
				x.drop(w)
			case len(w.slots) > 4*windowLimit(w.count):
				x.compact(w)
			}
			return
		}
	}
	delete(x.fallback, id)
}

// compact gives back the slots a window no longer needs. When its live
// values span too much to shrink around, they move into the map, each
// under the one spelling canonicalValue accepts for it, and the window goes.
func (x *corrIndex) compact(w *corrWindow) {
	if w.end <= 2*windowLimit(w.count) {
		w.resize(max(w.end, windowLimit(w.count)))
		return
	}
	mask := len(w.slots) - 1
	for i := range w.end {
		if s := w.slots[(w.head+i)&mask]; s != 0 {
			id := CorrelationID{Backend: w.backend, PID: w.pid, Value: strconv.FormatUint(w.base+uint64(i), 10)}
			x.fallback[id] = s - 1
		}
	}
	x.drop(w)
}

// drop forgets a window, so processes that have gone cost nothing.
func (x *corrIndex) drop(w *corrWindow) {
	ws := x.byPID[w.pid]
	if i := slices.Index(ws, w); i >= 0 {
		// Delete clears the vacated element, so the list's spare capacity
		// does not keep the window's slots reachable.
		ws = slices.Delete(ws, i, i+1)
	}
	if len(ws) == 0 {
		delete(x.byPID, w.pid)
	} else {
		x.byPID[w.pid] = ws
	}
	if x.last == w {
		x.last = nil
	}
}

func (w *corrWindow) pos(v uint64) (int, bool) {
	if w.count == 0 || v < w.base || v-w.base >= uint64(len(w.slots)) {
		return 0, false
	}
	return (w.head + int(v-w.base)) & (len(w.slots) - 1), true
}

func (w *corrWindow) get(v uint64) (int32, bool) {
	p, ok := w.pos(v)
	if !ok || w.slots[p] == 0 {
		return 0, false
	}
	return w.slots[p] - 1, true
}

// set stores slot at v and reports whether the window could hold it.
func (w *corrWindow) set(v uint64, slot int32) bool {
	if w.count == 0 {
		if w.slots == nil {
			w.slots = make([]int32, initialWindowSlots)
		}
		w.base, w.head, w.end = v, 0, 0
	}
	if v < w.base {
		return false
	}
	off := v - w.base
	if off >= maxWindowSlots {
		return false
	}
	if n := int(off) + 1; n > len(w.slots) {
		if ringSize(n) > ringSize(windowLimit(w.count+1)) {
			return false
		}
		w.resize(n)
	}
	w.slots[(w.head+int(off))&(len(w.slots)-1)] = slot + 1
	w.count++
	w.end = max(w.end, int(off)+1)
	return true
}

// ringSize is the power of two a ring holding n slots is allocated at.
func ringSize(n int) int {
	size := initialWindowSlots
	for size < n {
		size *= 2
	}
	return size
}

// resize reallocates the ring to hold n slots, n >= end, keeping every
// live value at its offset from base.
func (w *corrWindow) resize(n int) {
	slots := make([]int32, ringSize(n))
	mask := len(w.slots) - 1
	for i := range w.end {
		slots[i] = w.slots[(w.head+i)&mask]
	}
	w.slots, w.head = slots, 0
}

// del clears v and reports whether the window held it. Freeing the oldest
// value moves base past every empty slot after it.
func (w *corrWindow) del(v uint64) bool {
	p, ok := w.pos(v)
	if !ok || w.slots[p] == 0 {
		return false
	}
	w.slots[p] = 0
	w.count--
	if w.count == 0 {
		return true
	}
	mask := len(w.slots) - 1
	for w.slots[w.head] == 0 {
		w.head = (w.head + 1) & mask
		w.base++
		w.end--
	}
	return true
}
