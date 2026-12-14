package main

import (
	"os"
	"testing"
	"time"
)

// An attached run drains when the timeline signals pressure, not only on the
// drain ticker: at a high launch rate the ring fills long before the ticker
// fires, and every execution past its capacity is evicted.
func TestAnAttachedRunDrainsOnTimelinePressure(t *testing.T) {
	pressure := make(chan struct{}, 1)
	pressure <- struct{}{}
	drains := 0
	profileAttached(nil, []int{os.Getpid()}, attachConfig{
		duration:   300 * time.Millisecond,
		drainEvery: time.Hour,
		pressure:   pressure,
	}, func() { drains++ })
	if drains == 0 {
		t.Fatal("the run never drained on pressure; it waited for the drain ticker")
	}
}

// The consumer keeps delivering after the run ends: what the probes wrote
// before the stop can be more than the ring holds. The wait for it drains on
// pressure too.
func TestTheTailDrainsOnPressureUntilTheConsumerStops(t *testing.T) {
	pressure := make(chan struct{})
	drained := make(chan struct{})
	done := make(chan struct{})
	cancelled := false
	cancel := func() {
		cancelled = true
		// The consumer stops only after the tail has taken its pressure
		// signal and drained, so a settle that stops listening at cancel
		// leaves the send waiting until the watchdog gives up.
		go func() {
			defer close(done)
			select {
			case pressure <- struct{}{}:
			case <-time.After(5 * time.Second):
				return
			}
			select {
			case <-drained:
			case <-time.After(5 * time.Second):
			}
		}()
	}
	drains := 0
	settle(10*time.Millisecond, cancel, done, pressure, func() {
		drains++
		if drains == 1 {
			close(drained)
		}
	})
	if !cancelled {
		t.Fatal("settle did not stop the consumer")
	}
	if drains == 0 {
		t.Fatal("the tail did not drain on pressure while the consumer finished")
	}
}
