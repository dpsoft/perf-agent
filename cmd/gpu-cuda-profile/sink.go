package main

import (
	"io"

	"github.com/dpsoft/perf-agent/gpu"
	"github.com/dpsoft/perf-agent/pprof"
)

// profileSink accumulates projected snapshots into the profile this command
// writes. The profile, not the timeline, is what lasts the whole run.
type profileSink struct {
	builders     *pprof.ProfileBuilders
	cfg          gpu.ProjectionConfig
	perExecution bool
	// rows counts projected rows: one per execution, or one per PC sample
	// when PC sampling is on.
	rows int
}

func newProfileSink(store *gpu.ModuleStore, perExecution bool) *profileSink {
	return &profileSink{
		builders: pprof.NewProfileBuilders(pprof.BuildersOptions{SampleRate: 1}),
		// One gpu_pc budget for the run: the profile accumulates across
		// snapshots, so a budget per snapshot would allow one ceiling of
		// distinct values per snapshot.
		cfg: gpu.ProjectionConfig{
			Modules:  store,
			PCLabels: gpu.NewPCLabelBudget(0),
			// gpu_correlation is the one label unique per execution; leaving
			// it off is what lets samples with the same stack merge.
			OmitCorrelationLabel: !perExecution,
		},
		perExecution: perExecution,
	}
}

// add projects snap into the profile and returns the projection's own losses.
func (s *profileSink) add(snap gpu.Snapshot) gpu.ProjectionStats {
	samples, stats := gpu.ProjectExecutionsWith(snap, s.cfg)
	for i := range samples {
		if !s.perExecution {
			// The projection marks every row SampleAggregated, which tells
			// the builder to append it as it is. Clearing it makes the
			// builder merge rows with the same stack and labels.
			samples[i].Aggregation = pprof.SampleAggregation(false)
		}
		s.builders.AddSample(&samples[i])
	}
	s.rows += len(samples)
	return stats
}

// samples is how many samples the profile holds.
func (s *profileSink) samples() int {
	n := 0
	for _, b := range s.builders.Builders {
		n += len(b.Profile.Sample)
	}
	return n
}

// write writes the profile. Every GPU sample shares one sample type, so
// there is at most one builder.
func (s *profileSink) write(w io.Writer) error {
	for _, b := range s.builders.Builders {
		_, err := b.Write(w)
		return err
	}
	return nil
}
