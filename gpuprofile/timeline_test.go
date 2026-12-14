package gpuprofile

import (
	"strconv"
	"testing"

	"github.com/dpsoft/perf-agent/gpu"
)

// At a high launch rate more launches wait for their execution than the
// default capacity holds. The profiler's timeline grows rather than drop
// their CPU stacks.
func TestTheProfilerTimelineGrowsForWaitingLaunches(t *testing.T) {
	tl := newTimeline(gpu.PCSamplingOff, gpu.NewModuleStore(gpu.ModuleStoreConfig{}))
	const waiting = 70000
	for i := range waiting {
		if err := tl.EmitLaunch(gpu.GPUKernelLaunch{
			Correlation: gpu.CorrelationID{Backend: gpu.BackendCUPTI, PID: 1, Value: strconv.Itoa(i)},
			TimeNs:      uint64(i + 1),
		}); err != nil {
			t.Fatal(err)
		}
	}
	lc := tl.Snapshot().LaunchCache
	if lc.EvictedCapacityUnjoined != 0 || lc.Live != waiting {
		t.Fatalf("%d of %d waiting launches evicted (%d live, capacity %d)",
			lc.EvictedCapacityUnjoined, waiting, lc.Live, lc.Capacity)
	}
}
