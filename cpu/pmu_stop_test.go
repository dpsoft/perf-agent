package cpu

import (
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"unsafe"

	"github.com/cilium/ebpf/ringbuf"
)

// fakeRing models the ringbuf.Reader contract the collector relies on: Read
// blocks while the ring is empty, Flush makes it return what is pending and
// then ErrFlushed, and Close makes it return ErrClosed.
type fakeRing struct {
	mu      sync.Mutex
	cond    *sync.Cond
	pending [][]byte
	flushed bool
	closed  bool
	fail    error // returned once the pending records are read
	log     []string
}

func newFakeRing() *fakeRing {
	f := &fakeRing{}
	f.cond = sync.NewCond(&f.mu)
	return f
}

func (f *fakeRing) push(ps PidStat) {
	raw := slices.Clone(unsafe.Slice((*byte)(unsafe.Pointer(&ps)), unsafe.Sizeof(ps)))
	f.mu.Lock()
	f.pending = append(f.pending, raw)
	f.mu.Unlock()
	f.cond.Broadcast()
}

func (f *fakeRing) note(s string) {
	f.mu.Lock()
	f.log = append(f.log, s)
	f.mu.Unlock()
}

func (f *fakeRing) ReadInto(rec *ringbuf.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		switch {
		case f.closed:
			f.log = append(f.log, "read after close")
			return ringbuf.ErrClosed
		case len(f.pending) > 0:
			rec.RawSample = f.pending[0]
			f.pending = f.pending[1:]
			return nil
		case f.fail != nil:
			return f.fail
		case f.flushed:
			f.flushed = false
			f.log = append(f.log, "flushed returned")
			return ringbuf.ErrFlushed
		}
		f.cond.Wait()
	}
}

func (f *fakeRing) Flush() error {
	f.mu.Lock()
	f.flushed = true
	f.log = append(f.log, "flush")
	f.mu.Unlock()
	f.cond.Broadcast()
	return nil
}

func (f *fakeRing) Close() error {
	f.mu.Lock()
	f.closed = true
	f.log = append(f.log, "close")
	f.mu.Unlock()
	f.cond.Broadcast()
	return nil
}

func totalSamples(c *CPUUsageCollector) uint64 {
	var n uint64
	for _, p := range c.GetSnapshot(false).Processes {
		n += p.SampleCount
	}
	return n
}

// Stop freezes the producer first, so records its in-flight handlers submit
// during the freeze are in the ring; it then flushes, reads everything up to
// ErrFlushed and only then closes the reader. Every record submitted before
// the freeze completed is counted.
func TestStopReadsEveryRecordSubmittedBeforeTheFreeze(t *testing.T) {
	ring := newFakeRing()
	c := newCollector(ring)
	c.Start()

	for i := range 500 {
		ring.push(PidStat{TGID: uint32(1 + i%3), DeltaNs: 1000, Cycles: 10})
	}
	freeze := func() error {
		ring.note("freeze")
		for range 300 { // handlers that were past the freeze check
			ring.push(PidStat{TGID: 9, DeltaNs: 1000, Cycles: 10})
		}
		return nil
	}
	if err := c.Stop(freeze); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	if got := totalSamples(c); got != 800 {
		t.Errorf("samples = %d, want 800", got)
	}
	want := []string{"freeze", "flush", "flushed returned", "close"}
	if !slices.Equal(ring.log, want) {
		t.Errorf("order = %q, want %q", ring.log, want)
	}
}

// A freeze that could not confirm the producer stopped is reported, and the
// reader is still drained and closed.
func TestStopReportsAnIncompleteFreeze(t *testing.T) {
	ring := newFakeRing()
	c := newCollector(ring)
	c.Start()
	ring.push(PidStat{TGID: 1, DeltaNs: 1000})

	errBusy := errors.New("handlers still running")
	if err := c.Stop(func() error { return errBusy }); !errors.Is(err, errBusy) {
		t.Fatalf("Stop error = %v, want %v", err, errBusy)
	}
	if got := totalSamples(c); got != 1 {
		t.Errorf("samples = %d, want 1", got)
	}
	if !slices.Contains(ring.log, "close") {
		t.Errorf("reader not closed: %q", ring.log)
	}
}

// Snapshots taken while the reader is folding records in are race-free;
// run with -race.
func TestSnapshotDuringCaptureIsRaceFree(t *testing.T) {
	ring := newFakeRing()
	c := newCollector(ring)
	c.Start()

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 2000 {
			ring.push(PidStat{TGID: uint32(1 + i%7), DeltaNs: 1000, RunqLatencyNs: 10, Cycles: 5})
		}
	})
	for range 200 {
		_ = c.GetSnapshot(true)
	}
	wg.Wait()
	if err := c.Stop(func() error { return nil }); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := totalSamples(c); got != 2000 {
		t.Errorf("samples = %d, want 2000", got)
	}
}

// A reader that ended on an error stopped folding records in, so whatever
// it had is partial: Stop reports that error even when the freeze, the
// flush and the close all succeed, and stopping again reports it again.
func TestStopReportsAReaderThatFailed(t *testing.T) {
	ring := newFakeRing()
	ring.push(PidStat{TGID: 1, DeltaNs: 1000})
	ring.fail = io.ErrUnexpectedEOF
	c := newCollector(ring)
	c.Start()

	stop := onceStop(c, func() error { return nil })
	for i := range 2 {
		if err := stop(); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Stop #%d error = %v, want %v", i+1, err, io.ErrUnexpectedEOF)
		}
	}
	if got := totalSamples(c); got != 1 {
		t.Errorf("samples = %d, want 1", got)
	}
}
