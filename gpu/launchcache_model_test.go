package gpu

import (
	"fmt"
	"slices"
	"strconv"
	"testing"

	"pgregory.net/rapid"
)

// corrGen draws correlation IDs the way producers send them, and the ways
// they misbehave: values counting up per process with gaps, repeats, values
// going backwards, large jumps, a process id reused by a new process whose
// counter starts again, and values that are not canonical decimal.
type corrGen struct {
	next map[[2]string]uint64
	seen []CorrelationID
}

func (g *corrGen) draw(t *rapid.T) CorrelationID {
	backend := rapid.SampledFrom([]GPUBackendID{BackendCUPTI, BackendLinuxDRM}).Draw(t, "backend")
	pid := rapid.Uint32Range(1, 3).Draw(t, "pid")
	k := [2]string{string(backend), strconv.Itoa(int(pid))}
	var value string
	switch rapid.IntRange(0, 9).Draw(t, "kind") {
	case 0, 1, 2, 3: // the common case: counting up with small gaps
		g.next[k] += rapid.Uint64Range(1, 3).Draw(t, "gap")
		value = strconv.FormatUint(g.next[k], 10)
	case 4: // a repeat of something already seen
		if len(g.seen) > 0 {
			return rapid.SampledFrom(g.seen).Draw(t, "repeat")
		}
		value = "1"
	case 5: // backwards
		value = strconv.FormatUint(rapid.Uint64Range(0, g.next[k]).Draw(t, "back"), 10)
	case 6: // a large jump
		g.next[k] += rapid.SampledFrom([]uint64{100, 1000, 5000, 1 << 20, 1 << 40}).Draw(t, "jump")
		value = strconv.FormatUint(g.next[k], 10)
	case 7: // the pid is reused by a process whose counter starts again
		g.next[k] = rapid.Uint64Range(0, 2).Draw(t, "restart")
		value = strconv.FormatUint(g.next[k], 10)
	case 8: // not canonical decimal
		value = rapid.SampledFrom([]string{"", "0", "007", "abc", "-1", "+1", "1e3", " 1",
			"18446744073709551615", "18446744073709551616"}).Draw(t, "odd")
	default: // the largest values
		value = strconv.FormatUint(^uint64(0)-rapid.Uint64Range(0, 2).Draw(t, "top"), 10)
	}
	id := CorrelationID{Backend: backend, PID: pid, Value: value}
	g.seen = append(g.seen, id)
	return id
}

func launchKeys(ls []GPUKernelLaunch) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = fmt.Sprintf("%s/%d/%q/%s/%d", l.Correlation.Backend, l.Correlation.PID, l.Correlation.Value, l.KernelName, l.TimeNs)
	}
	slices.Sort(out)
	return out
}

// LaunchCache answers every operation exactly as the map-indexed cache it
// replaced: the same launches found and missed, the same evictions, growth,
// joins and counters, whatever the correlation values look like.
func TestLaunchCacheMatchesTheMapIndexedModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		capacity := rapid.SampledFrom([]int{1, 2, 3, 8, 48, 300}).Draw(t, "capacity")
		cfg := LaunchCacheConfig{Capacity: capacity}
		if rapid.Bool().Draw(t, "grows") {
			cfg.MaxCapacity = capacity * rapid.IntRange(1, 4).Draw(t, "growth")
		}
		if rapid.Bool().Draw(t, "horizon") {
			cfg.HorizonNs = rapid.Uint64Range(1, 5000).Draw(t, "horizonNs")
		}
		if rapid.Bool().Draw(t, "advance") {
			cfg.MaxAdvanceNs = rapid.Uint64Range(1, 3000).Draw(t, "maxAdvanceNs")
		}
		got, want := NewLaunchCache(cfg), newRefLaunchCache(cfg)
		gen := &corrGen{next: map[[2]string]uint64{}}
		var now uint64

		steps := rapid.IntRange(1, 1000).Draw(t, "steps")
		for step := range steps {
			switch rapid.IntRange(0, 9).Draw(t, "op") {
			case 0, 1, 2, 3, 4:
				switch rapid.IntRange(0, 9).Draw(t, "clock") {
				case 0:
					now -= min(now, rapid.Uint64Range(0, 500).Draw(t, "rewind"))
				case 1:
					now += rapid.Uint64Range(1000, 100_000).Draw(t, "leap")
				default:
					now += rapid.Uint64Range(0, 400).Draw(t, "tick")
				}
				l := GPUKernelLaunch{Correlation: gen.draw(t), KernelName: fmt.Sprintf("k%d", step), TimeNs: now}
				got.Put(l)
				want.Put(l)
			case 5, 6, 7:
				id := gen.draw(t)
				gl, gok := got.Get(id)
				wl, wok := want.Get(id)
				if gok != wok || launchKeys([]GPUKernelLaunch{gl})[0] != launchKeys([]GPUKernelLaunch{wl})[0] {
					t.Fatalf("step %d Get(%+v) = %v %+v, model %v %+v", step, id, gok, gl, wok, wl)
				}
			case 8:
				id := gen.draw(t)
				got.MarkJoined(id)
				want.MarkJoined(id)
			default:
				if g, w := launchKeys(got.Entries()), launchKeys(want.Entries()); !slices.Equal(g, w) {
					t.Fatalf("step %d Entries:\n got %v\nwant %v", step, g, w)
				}
			}
			if g, w := got.Stats(), want.Stats(); g != w {
				t.Fatalf("step %d Stats:\n got %+v\nwant %+v", step, g, w)
			}
			if g, w := got.Len(), want.Len(); g != w {
				t.Fatalf("step %d Len %d, model %d", step, g, w)
			}
			checkWindowBounds(t, got)
		}
		if g, w := launchKeys(got.Entries()), launchKeys(want.Entries()); !slices.Equal(g, w) {
			t.Fatalf("final Entries:\n got %v\nwant %v", g, w)
		}
	})
}
