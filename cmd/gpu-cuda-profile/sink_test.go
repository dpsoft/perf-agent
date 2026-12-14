package main

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dpsoft/perf-agent/gpu"
	pp "github.com/dpsoft/perf-agent/pprof"
	"github.com/google/pprof/profile"
	"pgregory.net/rapid"
)

// execSpec is one kernel execution, and optionally the launch that issued it.
type execSpec struct {
	pid      uint32
	kernel   string
	queue    string
	stack    string // CPU stack leaf; empty means no launch is emitted
	duration uint64
}

// feed emits specs into a fresh profiler timeline and adds a snapshot to sink
// after each index in drains (and once at the end).
func feed(t interface {
	Helper()
	Fatalf(string, ...any)
}, sink *profileSink, specs []execSpec, drains map[int]bool) {
	t.Helper()
	tl := newTimeline(gpu.PCSamplingOff, gpu.NewModuleStore(gpu.ModuleStoreConfig{}))
	for i, s := range specs {
		corr := gpu.CorrelationID{Backend: gpu.BackendCUPTI, PID: s.pid, Value: strconv.Itoa(i + 1)}
		queue := gpu.GPUQueueRef{Backend: gpu.BackendCUPTI, QueueID: s.queue}
		start := uint64(i+1) * 1000
		if s.stack != "" {
			if err := tl.EmitLaunch(gpu.GPUKernelLaunch{
				Correlation: corr,
				Queue:       queue,
				KernelName:  s.kernel,
				TimeNs:      start - 1,
				Launch: gpu.LaunchContext{
					PID:      s.pid,
					TID:      s.pid,
					TimeNs:   start - 1,
					CPUStack: []pp.Frame{{Name: s.stack}, {Name: "main"}},
				},
			}); err != nil {
				t.Fatalf("launch %d: %v", i, err)
			}
		}
		if err := tl.EmitExec(gpu.GPUKernelExec{
			Correlation: corr,
			Queue:       queue,
			KernelName:  s.kernel,
			StartNs:     start,
			EndNs:       start + s.duration,
		}); err != nil {
			t.Fatalf("exec %d: %v", i, err)
		}
		if drains[i] {
			sink.add(tl.Snapshot())
		}
	}
	sink.add(tl.Snapshot())
}

func written(t interface {
	Helper()
	Fatalf(string, ...any)
}, sink *profileSink) *profile.Profile {
	t.Helper()
	var buf bytes.Buffer
	if err := sink.write(&buf); err != nil {
		t.Fatalf("write: %v", err)
	}
	pr, err := profile.Parse(&buf)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return pr
}

func sameKernel(n int) []execSpec {
	specs := make([]execSpec, n)
	for i := range specs {
		specs[i] = execSpec{pid: 7, kernel: "k", queue: "q", duration: 5}
	}
	return specs
}

// By default executions with the same stack and labels merge into one
// sample: memory grows with distinct stacks, not with kernels. The total is
// unchanged and the per-execution correlation label is gone.
func TestExecutionsMergeByDefault(t *testing.T) {
	sink := newProfileSink(gpu.NewModuleStore(gpu.ModuleStoreConfig{}), false)
	feed(t, sink, sameKernel(100), map[int]bool{49: true})
	pr := written(t, sink)
	if sink.rows != 100 || sink.samples() != 1 {
		t.Fatalf("%d rows into %d samples, want 100 rows into 1 sample", sink.rows, sink.samples())
	}
	if len(pr.Sample) != 1 || pr.Sample[0].Value[0] != 100*5 {
		t.Fatalf("profile has %d samples, first %v; want 1 sample of 500 ns", len(pr.Sample), pr.Sample[0].Value)
	}
	if _, ok := pr.Sample[0].Label["gpu_correlation"]; ok {
		t.Error("a merged sample still carries gpu_correlation")
	}
}

// -per-execution-samples keeps today's shape: one sample per execution, each
// with its gpu_correlation.
func TestPerExecutionSamplesKeepOneSampleEach(t *testing.T) {
	sink := newProfileSink(gpu.NewModuleStore(gpu.ModuleStoreConfig{}), true)
	feed(t, sink, sameKernel(100), map[int]bool{49: true})
	pr := written(t, sink)
	if sink.rows != 100 || sink.samples() != 100 || len(pr.Sample) != 100 {
		t.Fatalf("%d rows, %d samples, %d in the profile; want 100 of each", sink.rows, sink.samples(), len(pr.Sample))
	}
	for _, s := range pr.Sample {
		if len(s.Label["gpu_correlation"]) != 1 {
			t.Fatal("a per-execution sample lost its gpu_correlation")
		}
	}
}

// sampleKey is a sample's identity once gpu_correlation is set aside: its
// stack and every remaining label.
func sampleKey(s *profile.Sample) string {
	var b strings.Builder
	for _, loc := range s.Location {
		for _, l := range loc.Line {
			b.WriteString(l.Function.Name)
			b.WriteByte(';')
		}
	}
	for _, k := range slices.Sorted(maps.Keys(s.Label)) {
		if k == "gpu_correlation" {
			continue
		}
		fmt.Fprintf(&b, "|%s=%v", k, s.Label[k])
	}
	return b.String()
}

// Merging loses nothing but the correlation: for any run, split into drains
// anywhere, the merged profile holds exactly the per-execution profile's time
// per stack and label set, once per key.
func TestMergedProfileEqualsThePerExecutionOneSummed(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		specs := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) execSpec {
			return execSpec{
				pid:      rapid.Uint32Range(1, 3).Draw(t, "pid"),
				kernel:   rapid.SampledFrom([]string{"axpy", "scale", "gemm"}).Draw(t, "kernel"),
				queue:    rapid.SampledFrom([]string{"1", "2"}).Draw(t, "queue"),
				stack:    rapid.SampledFrom([]string{"", "train", "eval"}).Draw(t, "stack"),
				duration: rapid.Uint64Range(1, 1_000_000).Draw(t, "duration"),
			}
		}), 1, 300).Draw(t, "specs")
		drains := map[int]bool{}
		for _, i := range rapid.SliceOfN(rapid.IntRange(0, len(specs)-1), 0, 5).Draw(t, "drains") {
			drains[i] = true
		}

		merged := newProfileSink(gpu.NewModuleStore(gpu.ModuleStoreConfig{}), false)
		feed(t, merged, specs, drains)
		each := newProfileSink(gpu.NewModuleStore(gpu.ModuleStoreConfig{}), true)
		feed(t, each, specs, drains)

		if merged.rows != len(specs) || each.rows != len(specs) || each.samples() != len(specs) {
			t.Fatalf("rows merged=%d each=%d, samples each=%d; want %d", merged.rows, each.rows, each.samples(), len(specs))
		}
		want := map[string]int64{}
		for _, s := range written(t, each).Sample {
			want[sampleKey(s)] += s.Value[0]
		}
		got := map[string]int64{}
		for _, s := range written(t, merged).Sample {
			if _, ok := s.Label["gpu_correlation"]; ok {
				t.Fatalf("merged sample carries gpu_correlation: %v", s.Label)
			}
			k := sampleKey(s)
			if _, dup := got[k]; dup {
				t.Fatalf("two merged samples share stack and labels %q", k)
			}
			got[k] = s.Value[0]
		}
		if !maps.Equal(got, want) {
			t.Fatalf("merged %v\nper-execution summed %v", got, want)
		}
		if merged.samples() != len(got) {
			t.Fatalf("samples() = %d, profile has %d", merged.samples(), len(got))
		}
	})
}
