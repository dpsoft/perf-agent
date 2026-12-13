package interp

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cilium/ebpf"
)

// step is what one Enroll call of scriptedModule does.
type step int

const (
	stepPublish   step = iota // recognised: publish through the fence, then claim nothing
	stepRetryable             // ErrRetryable
	stepFail                  // a permanent error
)

// scriptedModule runs one step per Enroll call and publishes through the
// fence it is given, the way a real module writes its per-PID row.
type scriptedModule struct {
	mu        sync.Mutex
	steps     []step
	calls     int
	published int
}

func (f *scriptedModule) ID() uint32                  { return 1 }
func (f *scriptedModule) Name() string                { return "scripted" }
func (f *scriptedModule) ProgramName(Flavour) string  { return "" }
func (f *scriptedModule) Bind(*ebpf.Collection) error { return nil }
func (f *scriptedModule) Detach(uint32) error         { return nil }
func (f *scriptedModule) Counters(bool) string        { return "" }
func (f *scriptedModule) Close() error                { return nil }
func (f *scriptedModule) Spec() (*ebpf.CollectionSpec, error) {
	return nil, errors.New("unused")
}

func (f *scriptedModule) Enroll(pid uint32, fence Fence) (Range, bool, error) {
	f.mu.Lock()
	s := f.steps[min(f.calls, len(f.steps)-1)]
	f.calls++
	f.mu.Unlock()
	switch s {
	case stepRetryable:
		return Range{}, true, fmt.Errorf("%w: not yet", ErrRetryable)
	case stepFail:
		return Range{}, true, errors.New("unsupported build")
	}
	ok, err := fence(func() error {
		f.mu.Lock()
		f.published++
		f.mu.Unlock()
		return nil
	})
	if err != nil {
		return Range{}, true, err
	}
	if !ok {
		return Range{}, true, ErrStale
	}
	return Range{}, true, nil // recognised, publishes its row, claims no range
}

func (f *scriptedModule) pubs() int { f.mu.Lock(); defer f.mu.Unlock(); return f.published }

func refusing(func() error) (bool, error) { return false, nil }

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *logSink) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestARefusedFenceInstallsNoClaimAndIsNotAFailure(t *testing.T) {
	f := &scriptedModule{steps: []step{stepPublish}}
	s := &Set{stop: make(chan struct{}), entries: []*entry{{mod: f}}}
	defer func() { _ = s.Close() }()
	var log logSink
	res := s.EnrollFenced(7, refusing, log.logf)
	if !res.Recognised || !res.Stale || res.Err != nil {
		t.Fatalf("result %+v, want recognised, stale, no error", res)
	}
	if f.pubs() != 0 {
		t.Fatal("a refused fence published")
	}
	if log.has("REFUSED") {
		t.Fatal("a stale owner was logged as a refusal")
	}
}

func TestARetryAfterTransitionPublishesNothing(t *testing.T) {
	prev := retrySchedule
	retrySchedule = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	defer func() { retrySchedule = prev }()
	f := &scriptedModule{steps: []step{stepRetryable, stepPublish}}
	s := &Set{stop: make(chan struct{}), entries: []*entry{{mod: f}}}
	hook := 0
	s.SetRetryFailureHook(func(uint32, error) { hook++ })
	var log logSink
	open := true
	var omu sync.Mutex
	fence := func(publish func() error) (bool, error) {
		omu.Lock()
		defer omu.Unlock()
		if !open {
			return false, nil
		}
		return true, publish()
	}
	res := s.EnrollFenced(7, fence, log.logf)
	if !res.Retrying {
		t.Fatalf("result %+v, want retrying", res)
	}
	omu.Lock()
	open = false // the owner changes before the retry runs
	omu.Unlock()
	time.Sleep(60 * time.Millisecond)
	_ = s.Close()
	if f.pubs() != 0 || hook != 0 || log.has("REFUSED") {
		t.Fatalf("after a transition the retry published %d, hook %d, refused-logged %v", f.pubs(), hook, log.has("REFUSED"))
	}
}

func TestFirstFailureAndRetryFailureAreEachCountedOnce(t *testing.T) {
	prev := retrySchedule
	retrySchedule = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	defer func() { retrySchedule = prev }()
	var log logSink

	first := &scriptedModule{steps: []step{stepFail}}
	s := &Set{stop: make(chan struct{}), entries: []*entry{{mod: first}}}
	hook := 0
	s.SetRetryFailureHook(func(uint32, error) { hook++ })
	if res := s.EnrollFenced(7, OpenFence, log.logf); res.Err == nil || hook != 0 {
		t.Fatalf("first-attempt failure: res %+v hook %d, want Err and no hook", res, hook)
	}
	_ = s.Close()

	retryFail := &scriptedModule{steps: []step{stepRetryable, stepFail}}
	s = &Set{stop: make(chan struct{}), entries: []*entry{{mod: retryFail}}}
	hook = 0
	s.SetRetryFailureHook(func(uint32, error) { hook++ })
	if res := s.EnrollFenced(7, OpenFence, log.logf); res.Err != nil {
		t.Fatalf("a retryable first attempt is not this call's failure: %v", res.Err)
	}
	time.Sleep(60 * time.Millisecond)
	_ = s.Close()
	if hook != 1 {
		t.Fatalf("a retry ending in failure fired the hook %d times, want 1", hook)
	}

	retryStale := &scriptedModule{steps: []step{stepRetryable, stepPublish}}
	s = &Set{stop: make(chan struct{}), entries: []*entry{{mod: retryStale}}}
	hook = 0
	s.SetRetryFailureHook(func(uint32, error) { hook++ })
	calls := 0
	staleAfterFirst := func(publish func() error) (bool, error) {
		calls++
		return false, nil
	}
	s.EnrollFenced(7, staleAfterFirst, log.logf)
	time.Sleep(60 * time.Millisecond)
	_ = s.Close()
	if hook != 0 {
		t.Fatalf("a retry ending stale fired the hook %d times, want 0", hook)
	}
}

// switchableFence refuses once closed, whether or not anything publishes.
type switchableFence struct {
	mu     sync.Mutex
	closed bool
}

func (s *switchableFence) close() { s.mu.Lock(); s.closed = true; s.mu.Unlock() }
func (s *switchableFence) fence(publish func() error) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, nil
	}
	return true, publish()
}

// Discovery failures that never reach a publication still belong to the
// owner that started the enrolment: after a transition they are stale, not
// counted and not logged.
func TestFailuresAfterATransitionAreStaleOnEveryPath(t *testing.T) {
	prev := retrySchedule
	retrySchedule = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	defer func() { retrySchedule = prev }()

	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"retryable until exhausted", []step{stepRetryable}},
		{"retry ends in a hard error", []step{stepRetryable, stepFail}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &scriptedModule{steps: tc.steps}
			s := &Set{stop: make(chan struct{}), entries: []*entry{{mod: f}}}
			hook := 0
			s.SetRetryFailureHook(func(uint32, error) { hook++ })
			var log logSink
			sf := &switchableFence{}
			if res := s.EnrollFenced(7, sf.fence, log.logf); !res.Retrying {
				t.Fatalf("want a retry, got %+v", res)
			}
			sf.close() // the owner changes while discovery keeps failing
			time.Sleep(60 * time.Millisecond)
			_ = s.Close()
			if hook != 0 || log.has("REFUSED") || log.has("gave up") {
				t.Fatalf("stale retry counted: hook %d, REFUSED %v, gave up %v", hook, log.has("REFUSED"), log.has("gave up"))
			}
		})
	}

	t.Run("first attempt fails after the owner changed", func(t *testing.T) {
		f := &scriptedModule{steps: []step{stepFail}}
		s := &Set{stop: make(chan struct{}), entries: []*entry{{mod: f}}}
		defer func() { _ = s.Close() }()
		var log logSink
		res := s.EnrollFenced(7, refusing, log.logf)
		if res.Err != nil || !res.Stale || log.has("REFUSED") {
			t.Fatalf("a failure under a stale owner was reported: %+v, REFUSED %v", res, log.has("REFUSED"))
		}
	})
}
