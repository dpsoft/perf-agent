package gpu

// corrIndex maps a correlation to its slot in LaunchCache's entry slab.
//
// Vendors hand out correlation values counting up per process, so most
// lookups need no hash at all: each (backend, pid) gets a window, a ring of
// slots indexed by value minus the oldest live value. A launch whose value
// cannot go in a window -- not canonical decimal, below the window's oldest
// live value, or too far ahead of it -- is kept in a map instead. A
// correlation is in exactly one of the two.
type corrIndex struct {
	byPID    map[uint32][]*corrWindow
	last     *corrWindow
	fallback map[CorrelationID]int32
}

// maxWindowSlots bounds one process's window: a value further than this past
// the oldest live value of its process goes to the map instead.
const maxWindowSlots = 1 << 20

const initialWindowSlots = 64

// corrWindow holds one process's live correlations, as slab indexes plus
// one (zero is an empty slot), from base onward.
type corrWindow struct {
	backend GPUBackendID
	pid     uint32
	base    uint64
	head    int
	count   int
	slots   []int32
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
			if w.count == 0 {
				x.drop(w)
			}
			return
		}
	}
	delete(x.fallback, id)
}

// drop forgets an empty window, so processes that have gone cost nothing.
func (x *corrIndex) drop(w *corrWindow) {
	ws := x.byPID[w.pid]
	for i, o := range ws {
		if o == w {
			ws = append(ws[:i], ws[i+1:]...)
			break
		}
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
		w.base, w.head = v, 0
	}
	if v < w.base {
		return false
	}
	off := v - w.base
	if off >= maxWindowSlots {
		return false
	}
	if off >= uint64(len(w.slots)) {
		w.grow(int(off) + 1)
	}
	w.slots[(w.head+int(off))&(len(w.slots)-1)] = slot + 1
	w.count++
	return true
}

// grow resizes the ring to the next power of two holding n slots.
func (w *corrWindow) grow(n int) {
	size := len(w.slots)
	for size < n {
		size *= 2
	}
	slots := make([]int32, size)
	for i := range len(w.slots) {
		slots[i] = w.slots[(w.head+i)&(len(w.slots)-1)]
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
	}
	return true
}
