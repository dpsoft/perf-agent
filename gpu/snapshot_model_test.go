package gpu

import (
	"fmt"
	"reflect"
	"strconv"
	"testing"

	"pgregory.net/rapid"
)

// Every snapshot reports as matched exactly the distinct launches its views
// were joined to, exact or heuristic; an exact view carries the launch that
// was emitted for its correlation; and a snapshot kept by the caller does not
// change as later snapshots are taken.
func TestSnapshotMatchesAreTheDistinctLaunchesItsViewsJoined(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		capacity := rapid.SampledFrom([]int{2, 8, 64}).Draw(t, "capacity")
		tl := NewTimeline(TimelineConfig{LaunchCache: LaunchCacheConfig{Capacity: capacity}})
		emitted := map[CorrelationID]GPUKernelLaunch{}
		type kept struct {
			snap  Snapshot
			views []ExecutionView
		}
		var keep []kept
		var now uint64
		next := map[uint32]uint64{}

		steps := rapid.IntRange(1, 300).Draw(t, "steps")
		for step := range steps {
			now += rapid.Uint64Range(1, 50).Draw(t, "tick")
			pid := rapid.Uint32Range(1, 2).Draw(t, "pid")
			kernel := rapid.SampledFrom([]string{"k_a", "k_b"}).Draw(t, "kernel")
			switch rapid.IntRange(0, 9).Draw(t, "op") {
			case 0, 1, 2, 3:
				next[pid] += rapid.Uint64Range(1, 2).Draw(t, "gap")
				value := strconv.FormatUint(next[pid], 10)
				if rapid.IntRange(0, 9).Draw(t, "odd") == 0 {
					value = "launch-" + value
				}
				l := GPUKernelLaunch{
					Correlation: CorrelationID{Backend: BackendCUPTI, PID: pid, Value: value},
					KernelName:  kernel,
					TimeNs:      now,
					Launch:      LaunchContext{PID: pid, TID: pid, TimeNs: now},
				}
				if err := tl.EmitLaunch(l); err != nil {
					t.Fatal(err)
				}
				emitted[l.Correlation] = l
			case 4, 5, 6:
				// An execution for a launch that may or may not be live.
				value := strconv.FormatUint(rapid.Uint64Range(1, next[pid]+1).Draw(t, "value"), 10)
				if err := tl.EmitExec(GPUKernelExec{
					Correlation: CorrelationID{Backend: BackendCUPTI, PID: pid, Value: value},
					KernelName:  kernel, StartNs: now, EndNs: now + 5,
				}); err != nil {
					t.Fatal(err)
				}
			case 7:
				// No correlation: the heuristic join.
				if err := tl.EmitExec(GPUKernelExec{
					Correlation: noCorrelation(pid),
					KernelName:  kernel, StartNs: now, EndNs: now + 5,
				}); err != nil {
					t.Fatal(err)
				}
			default:
				snap := tl.Snapshot()
				distinct := map[CorrelationID]bool{}
				for i, v := range snap.Executions {
					if v.Join != JoinExact && v.Join != JoinHeuristic {
						continue
					}
					if v.Launch == nil {
						t.Fatalf("step %d view %d joined %v with no launch", step, i, v.Join)
					}
					distinct[v.Launch.Correlation] = true
					if v.Join == JoinExact {
						if want := emitted[v.Exec.Correlation]; !reflect.DeepEqual(*v.Launch, want) {
							t.Fatalf("step %d view %d exact launch %+v, emitted %+v", step, i, *v.Launch, want)
						}
					}
				}
				if got := snap.JoinStats.MatchedLaunchCount; got != uint64(len(distinct)) {
					t.Fatalf("step %d MatchedLaunchCount %d, views joined %d distinct launches", step, got, len(distinct))
				}
				views := make([]ExecutionView, len(snap.Executions))
				for i, v := range snap.Executions {
					views[i] = v
					if v.Launch != nil {
						l := *v.Launch
						views[i].Launch = &l
					}
				}
				keep = append(keep, kept{snap: snap, views: views})
			}
		}
		for k, kp := range keep {
			for i, v := range kp.snap.Executions {
				if !reflect.DeepEqual(v.Launch, kp.views[i].Launch) {
					t.Fatalf("snapshot %d view %d changed after later snapshots: %+v, was %+v", k, i, v.Launch, kp.views[i].Launch)
				}
			}
		}
	})
}

func TestSnapshotModelReachesBothJoins(t *testing.T) {
	// The property above means little if its generator never joins: check
	// one fixed sequence reaches both kinds.
	tl := NewTimeline(TimelineConfig{})
	for i, k := range []string{"k_a", "k_b"} {
		v := fmt.Sprint(i + 1)
		_ = tl.EmitLaunch(GPUKernelLaunch{Correlation: CorrelationID{Backend: BackendCUPTI, PID: 1, Value: v}, KernelName: k, TimeNs: 10, Launch: LaunchContext{PID: 1, TID: 1, TimeNs: 10}})
	}
	_ = tl.EmitExec(GPUKernelExec{Correlation: CorrelationID{Backend: BackendCUPTI, PID: 1, Value: "1"}, KernelName: "k_a", StartNs: 20, EndNs: 25})
	_ = tl.EmitExec(GPUKernelExec{Correlation: noCorrelation(1), KernelName: "k_b", StartNs: 30, EndNs: 35})
	s := tl.Snapshot()
	if s.JoinStats.ExactExecutionJoinCount != 1 || s.JoinStats.HeuristicExecutionJoinCount != 1 || s.JoinStats.MatchedLaunchCount != 2 {
		t.Fatalf("join stats %+v", s.JoinStats)
	}
}

// A snapshot counts each correlation it matches once, even when its launch
// is evicted and put again, or replaced, while the snapshot runs; the next
// snapshot counts it afresh.
func TestAMatchIsCountedOncePerCorrelationPerSnapshot(t *testing.T) {
	c := NewLaunchCache(LaunchCacheConfig{Capacity: 1})
	x := CorrelationID{Backend: BackendCUPTI, PID: 1, Value: "1"}
	y := CorrelationID{Backend: BackendCUPTI, PID: 1, Value: "2"}
	first := func(want bool, what string) {
		t.Helper()
		_, ok, f := c.getMatched(x)
		if !ok || f != want {
			t.Errorf("%s: found %v, first %v; want first %v", what, ok, f, want)
		}
	}
	c.beginMatchEpoch()
	c.Put(GPUKernelLaunch{Correlation: x})
	first(true, "first match")
	first(false, "second match")
	c.Put(GPUKernelLaunch{Correlation: x, KernelName: "replaced"})
	first(false, "after a replace")
	c.Put(GPUKernelLaunch{Correlation: y}) // evicts x
	c.Put(GPUKernelLaunch{Correlation: x}) // evicts y, x put again
	first(false, "after eviction and a new put")
	c.beginMatchEpoch()
	first(true, "next snapshot")

	gone := CorrelationID{Backend: BackendCUPTI, PID: 1, Value: "99"}
	if !c.markJoinedMatched(gone) || c.markJoinedMatched(gone) {
		t.Error("a heuristic match on a launch already gone is not counted exactly once")
	}
}
