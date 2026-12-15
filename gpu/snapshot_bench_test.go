package gpu

import "testing"

// A drain of the 64-process load: every execution finds its launch.
func BenchmarkSnapshotJoined(b *testing.B) {
	const n = 32_768
	ls := churnLaunches(n)
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		tl := NewTimeline(TimelineConfig{LaunchCache: LaunchCacheConfig{MaxCapacity: DefaultLaunchCacheMaxCapacity}})
		for i := range ls {
			_ = tl.EmitLaunch(ls[i])
			_ = tl.EmitExec(GPUKernelExec{Correlation: ls[i].Correlation, KernelName: "k", StartNs: ls[i].TimeNs + 1, EndNs: ls[i].TimeNs + 2})
		}
		b.StartTimer()
		if s := tl.Snapshot(); s.JoinStats.ExactExecutionJoinCount != n {
			b.Fatalf("%d exact joins, want %d", s.JoinStats.ExactExecutionJoinCount, n)
		}
	}
}
