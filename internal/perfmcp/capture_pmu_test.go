//go:build linux

package perfmcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dpsoft/perf-agent/internal/capture"
	"github.com/dpsoft/perf-agent/internal/capture/capturetest"
)

// manifestFiles are the names the committed manifest of r identifies.
func manifestFiles(t *testing.T, e *jobEnv, r captureResult) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.profiles, r.Capture.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Files []struct {
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range m.Files {
		if f.SHA256 == "" {
			t.Errorf("%s has no digest", f.Name)
		}
		names = append(names, f.Name)
	}
	return names
}

// A cpu and pmu capture keeps the counters beside the profile, and derives
// the profile only: the counters are not a pprof.
func TestCaptureWithCountersKeepsThem(t *testing.T) {
	e, c := newCapEnv(t, jobOpts{})
	r, _ := waitResult(t, c, startCapture(t, c, map[string]any{
		"command": workloadCmd(t), "duration": "1s", "modes": []string{"cpu", "pmu"},
	}))
	if r.Derived != derivedReady || len(r.Profiles) != 1 || r.Profiles[0].Mode != "cpu" || r.Profiles[0].Open == nil {
		t.Fatalf("derived %q, profiles %+v", r.Derived, r.Profiles)
	}
	if !slices.Equal(r.Capture.Modes, []string{"cpu", "pmu"}) {
		t.Errorf("modes %v", r.Capture.Modes)
	}
	files := manifestFiles(t, e, r)
	if !slices.ContainsFunc(files, func(n string) bool { return strings.HasSuffix(n, "-"+capture.PMUFile) }) {
		t.Errorf("manifest files %v hold no counters", files)
	}
}

// Counters alone are a capture: nothing to derive, nothing failed.
func TestCaptureOfCountersAlone(t *testing.T) {
	e, c := newCapEnv(t, jobOpts{})
	r, _ := waitResult(t, c, startCapture(t, c, map[string]any{
		"command": workloadCmd(t), "duration": "1s", "modes": []string{"pmu"},
	}))
	if r.Derived == derivedFailed || len(r.Profiles) != 0 {
		t.Fatalf("derived %q (%s), profiles %+v", r.Derived, r.DeriveError, r.Profiles)
	}
	if files := manifestFiles(t, e, r); len(files) != 1 || !strings.HasSuffix(files[0], "-"+capture.PMUFile) {
		t.Errorf("manifest files %v", files)
	}
}

// perf-agent that wrote no counters fails the capture, naming the file.
func TestCaptureWithoutTheCountersFileFails(t *testing.T) {
	text := failedCapture(t, jobOpts{fake: capturetest.FakeOptions{Mode: capturetest.FakeNoFile}},
		map[string]any{"duration": "1s", "modes": []string{"pmu"}}, nil)
	if !strings.Contains(text, string(capture.CodeNoOutput)) || !strings.Contains(text, capture.PMUFile) {
		t.Errorf("failure %s", text)
	}
}

// A counters file over its bound fails as too large.
func TestCaptureWithHugeCountersFails(t *testing.T) {
	text := failedCapture(t, jobOpts{fake: capturetest.FakeOptions{Mode: capturetest.FakeHugeFile}},
		map[string]any{"duration": "1s", "modes": []string{"pmu"}}, nil)
	if !strings.Contains(text, string(capture.CodeTooLarge)) || !strings.Contains(text, capture.PMUFile) {
		t.Errorf("failure %s", text)
	}
}

func TestCheckModesKnowsPMU(t *testing.T) {
	s := &Server{}
	modes, err := s.checkModes([]string{"pmu", "cpu"})
	if err != nil || !slices.Equal(modes, []capture.Mode{capture.ModePMU, capture.ModeCPU}) {
		t.Fatalf("modes %v, err %v", modes, err)
	}
	_, err = s.checkModes([]string{"bogus"})
	if err == nil || !strings.Contains(err.Error(), "pmu") {
		t.Errorf("an unknown mode's error does not list pmu: %v", err)
	}
}

// A capture of counters needs room for them, not for a profile.
func TestCaptureNeedCountsTheCounters(t *testing.T) {
	c := CaptureLimits{MaxProfileBytes: 1 << 30, MaxExeclogBytes: 10}
	if got, want := c.captureNeed([]capture.Mode{capture.ModePMU}), capture.MaxCountersBytes; got != want {
		t.Errorf("pmu alone needs %d, want %d", got, want)
	}
	if got, want := c.captureNeed([]capture.Mode{capture.ModeCPU, capture.ModePMU}), 1<<30+capture.MaxCountersBytes; got != want {
		t.Errorf("cpu and pmu need %d, want %d", got, want)
	}
	if got, want := c.largestCapture(), 3<<30+10+capture.MaxCountersBytes; got != want {
		t.Errorf("largest capture %d, want %d", got, want)
	}
	// Under a profile bound below 4 MiB, the counters take that bound.
	small := CaptureLimits{MaxProfileBytes: 100}
	if got := small.captureNeed([]capture.Mode{capture.ModePMU}); got != 100 {
		t.Errorf("pmu alone under a 100-byte profile bound needs %d", got)
	}
}
