//go:build linux && (amd64 || arm64)

package pyunwind

import (
	"errors"
	"testing"
	"time"
)

// fakeTracee drives pollTraceStop on a logical clock: time moves only when a
// look costs lookCost or a sleep sleeps, so no schedule of the test process
// can change what these tests see.
type fakeTracee struct {
	now      time.Time
	start    time.Time
	lookCost time.Duration
	stopOn   int // the look that sees the stop; 0 means never
	lookErr  error

	looks  int
	yields []time.Duration // when each yield happened, since start
	sleeps []time.Duration // when each sleep began, since start
	slept  []time.Duration // how long each sleep was asked for
}

func newFakeTracee(lookCost time.Duration, stopOn int) *fakeTracee {
	t0 := time.Unix(1_000_000, 0)
	return &fakeTracee{now: t0, start: t0, lookCost: lookCost, stopOn: stopOn}
}

func (f *fakeTracee) ops() traceStopOps {
	return traceStopOps{
		now: func() time.Time { return f.now },
		look: func() (bool, error) {
			f.looks++
			f.now = f.now.Add(f.lookCost)
			if f.lookErr != nil {
				return false, f.lookErr
			}
			return f.stopOn != 0 && f.looks >= f.stopOn, nil
		},
		yield: func() { f.yields = append(f.yields, f.now.Sub(f.start)) },
		sleep: func(d time.Duration) {
			f.sleeps = append(f.sleeps, f.now.Sub(f.start))
			f.slept = append(f.slept, d)
			f.now = f.now.Add(d)
		},
	}
}

// The spin exists so that a stop landing just after the first miss is seen
// at once rather than after a whole poll: inside the window the loop yields
// and looks again, and it must not sleep.
func TestPollTraceStopSeesAStopInsideTheSpinWindowWithoutSleeping(t *testing.T) {
	f := newFakeTracee(10*time.Microsecond, 3)
	if err := pollTraceStop(42, time.Second, f.ops()); err != nil {
		t.Fatalf("pollTraceStop: %v", err)
	}
	if f.looks != 3 {
		t.Errorf("looked %d times, want 3", f.looks)
	}
	if len(f.sleeps) != 0 {
		t.Errorf("slept at %v while still inside the %s spin window", f.sleeps, tlsSpinWindow)
	}
	if len(f.yields) != 2 {
		t.Errorf("yielded %d times between 3 looks, want 2", len(f.yields))
	}
}

// Both sides of the boundary: every yield happens before the window ends,
// every sleep after it, and past the window each miss costs one poll.
func TestPollTraceStopYieldsInsideTheWindowAndSleepsOutsideIt(t *testing.T) {
	f := newFakeTracee(30*time.Microsecond, 0)
	_ = pollTraceStop(42, 5*time.Millisecond, f.ops())

	if len(f.yields) == 0 {
		t.Fatal("never yielded: the spin window is gone and the first miss sleeps")
	}
	for _, at := range f.yields {
		if at >= tlsSpinWindow {
			t.Errorf("yielded at %s, past the %s spin window: a thread that never stops "+
				"would burn a core for the whole timeout", at, tlsSpinWindow)
		}
	}
	if len(f.sleeps) == 0 {
		t.Fatal("never slept: past the spin window the loop must fall back to the poll")
	}
	for i, at := range f.sleeps {
		if at < tlsSpinWindow {
			t.Errorf("slept at %s, inside the %s spin window", at, tlsSpinWindow)
		}
		if f.slept[i] != tlsPollMax {
			t.Errorf("sleep %d asked for %s, want the %s poll", i, f.slept[i], tlsPollMax)
		}
	}
}

func TestPollTraceStopGivesUpAtTheDeadline(t *testing.T) {
	const timeout = 5 * time.Millisecond
	f := newFakeTracee(30*time.Microsecond, 0)
	err := pollTraceStop(42, timeout, f.ops())
	if err == nil {
		t.Fatal("reported a stop that never came")
	}
	if got := f.now.Sub(f.start); got < timeout {
		t.Errorf("gave up after %s, before the %s timeout", got, timeout)
	}
	if got := f.now.Sub(f.start); got > timeout+tlsPollMax+f.lookCost {
		t.Errorf("gave up after %s, more than one poll past the %s timeout", got, timeout)
	}
}

func TestPollTraceStopReturnsTheLookError(t *testing.T) {
	boom := errors.New("boom")
	f := newFakeTracee(10*time.Microsecond, 0)
	f.lookErr = boom
	if err := pollTraceStop(42, time.Second, f.ops()); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the look's error", err)
	}
	if f.looks != 1 {
		t.Errorf("looked %d times after an error, want 1", f.looks)
	}
}
