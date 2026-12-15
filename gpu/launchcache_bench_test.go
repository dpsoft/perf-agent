package gpu

import (
	"strconv"
	"testing"
)

// churnLaunches is the 64-process load: correlations counting up per process
// with small gaps, as CUPTI hands them out.
func churnLaunches(n int) []GPUKernelLaunch {
	const procs = 64
	next := make([]uint64, procs)
	out := make([]GPUKernelLaunch, n)
	for i := range out {
		p := i % procs
		next[p] += 1 + uint64(i%3)
		out[i] = GPUKernelLaunch{
			Correlation: CorrelationID{Backend: BackendCUPTI, PID: uint32(1000 + p), Value: strconv.FormatUint(next[p], 10)},
			KernelName:  "k",
			TimeNs:      uint64(i) * 4000,
		}
	}
	return out
}

// Each launch is put, and found by its execution about 100 ms later at
// 256k launches/s; the cache evicts the joined ones past capacity.
func BenchmarkLaunchCacheChurn(b *testing.B) {
	const lag = 25_000
	ls := churnLaunches(1 << 18)
	b.ReportAllocs()
	for b.Loop() {
		c := NewLaunchCache(LaunchCacheConfig{MaxCapacity: DefaultLaunchCacheMaxCapacity})
		for i := range ls {
			c.Put(ls[i])
			if i >= lag {
				if _, ok := c.Get(ls[i-lag].Correlation); !ok {
					b.Fatalf("launch %d evicted before its execution", i-lag)
				}
			}
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(ls)), "ns/launch")
}
