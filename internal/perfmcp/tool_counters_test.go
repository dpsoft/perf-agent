//go:build linux

package perfmcp

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dpsoft/perf-agent/internal/capture"
	"github.com/dpsoft/perf-agent/internal/capture/capturetest"
	"github.com/dpsoft/perf-agent/internal/pmfixture"
)

type countersAnswer struct {
	Capture   string `json:"capture"`
	Scope     string `json:"scope"`
	WindowNs  uint64 `json:"window_ns"`
	Excludes  string `json:"excludes"`
	Processes []struct {
		PID    uint32 `json:"pid"`
		Status string `json:"status"`
		Events map[string]struct {
			Status string  `json:"status"`
			Raw    *uint64 `json:"raw"`
			Reason string  `json:"reason"`
		} `json:"events"`
		Ratios map[string]struct {
			Status string  `json:"status"`
			Value  float64 `json:"value"`
		} `json:"ratios"`
	} `json:"processes"`
}

// countersCapture runs a capture of modes and returns its result and job.
func countersCapture(t *testing.T, o jobOpts, modes ...string) (*jobEnv, *testClient, captureResult, string) {
	t.Helper()
	e, c := newCapEnv(t, o)
	job := startCapture(t, c, map[string]any{"command": workloadCmd(t), "duration": "1s", "modes": modes})
	r, _ := waitResult(t, c, job)
	return e, c, r, job
}

func TestCountersOfACapture(t *testing.T) {
	_, c, r, job := countersCapture(t, jobOpts{}, "cpu", "pmu")
	for _, id := range []string{r.Capture.Capture, job} {
		var a countersAnswer
		c.callOK("counters", map[string]any{"capture": id}, &a)
		if a.Capture != r.Capture.Capture || a.Scope != "process" || a.WindowNs != 1e9 || a.Excludes == "" || len(a.Processes) != 1 {
			t.Fatalf("%s: %+v", id, a)
		}
		p := a.Processes[0]
		if p.PID != pmfixture.PMUPID || p.Status != "ok" || p.Ratios["ipc"].Value != 2.5 || *p.Events["cycles"].Raw != 1000 {
			t.Errorf("%s: process %+v", id, p)
		}
	}
}

// On a host with no PMU every event is unavailable with its reason, and
// no count stands in for it.
func TestCountersSayUnavailable(t *testing.T) {
	_, c, r, _ := countersCapture(t, jobOpts{fake: capturetest.FakeOptions{Mode: capturetest.FakePMUUnavailable}}, "pmu")
	var a countersAnswer
	text := c.callOK("counters", map[string]any{"capture": r.Capture.Capture}, &a)
	p := a.Processes[0]
	if p.Status != "unavailable" || len(p.Ratios) != 0 {
		t.Fatalf("process %+v", p)
	}
	for name, e := range p.Events {
		if e.Status != "unavailable" || e.Raw != nil || e.Reason != "no such device" {
			t.Errorf("%s: %+v", name, e)
		}
	}
	if strings.Contains(text, `"raw"`) {
		t.Errorf("an unavailable event carries a count: %s", text)
	}
}

func TestCountersOfACaptureWithoutPMU(t *testing.T) {
	_, c, r, _ := countersCapture(t, jobOpts{}, "cpu")
	text, isErr := c.call("counters", map[string]any{"capture": r.Capture.Capture})
	if !isErr {
		t.Fatalf("answered %s", text)
	}
	if w := toolErrorOf(t, text); w.Code != string(capture.CodeInvalidArgument) || !strings.Contains(w.Next, "modes including pmu") {
		t.Errorf("error %+v", w)
	}
}

func TestCountersOfAnUnknownCapture(t *testing.T) {
	_, c := newCapEnv(t, jobOpts{})
	text, isErr := c.call("counters", map[string]any{"capture": "adhoc/999"})
	if w := toolErrorOf(t, text); !isErr || w.Code != string(capture.CodeUnknownCapture) {
		t.Errorf("error %+v", w)
	}
	text, isErr = c.call("counters", map[string]any{"capture": "001"})
	if w := toolErrorOf(t, text); !isErr || w.Code != string(capture.CodeInvalidArgument) {
		t.Errorf("a bare id: %+v", w)
	}
}

// A capture still running has no counters yet: wait for it first.
func TestCountersOfARunningCapture(t *testing.T) {
	_, c := newCapEnv(t, jobOpts{})
	job := startCapture(t, c, map[string]any{"command": workloadCmd(t), "duration": "30s", "modes": []string{"pmu"}})
	text, isErr := c.call("counters", map[string]any{"capture": job})
	if w := toolErrorOf(t, text); !isErr || w.Code != string(capture.CodeInvalidArgument) || !strings.Contains(w.Next, "capture_wait") {
		t.Errorf("error %+v", w)
	}
	_, _ = c.call("capture_cancel", map[string]any{"id": job})
}

// Counters changed since the capture recorded them are refused.
func TestCountersChangedSinceTheCaptureAreRefused(t *testing.T) {
	e, c, r, _ := countersCapture(t, jobOpts{}, "pmu")
	var file string
	for _, n := range manifestFiles(t, e, r) {
		if strings.HasSuffix(n, "-"+capture.PMUFile) {
			file = filepath.Join(e.profiles, path.Dir(r.Capture.Manifest), n)
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(raw), "2.5", "3.5", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	text, isErr := c.call("counters", map[string]any{"capture": r.Capture.Capture})
	if w := toolErrorOf(t, text); !isErr || !strings.Contains(w.Message, "SHA-256") {
		t.Errorf("error %+v", w)
	}
}

// Counters over MaxResponseBytes are an error saying so, never a cut
// answer that has lost them.
func TestCountersOverTheResponseLimit(t *testing.T) {
	_, c, r, _ := countersCapture(t, jobOpts{limits: func(l *Limits) { l.MaxResponseBytes = 1024 }}, "pmu")
	text, isErr := c.call("counters", map[string]any{"capture": r.Capture.Capture})
	if !isErr {
		t.Fatalf("answered %s", text)
	}
	if w := toolErrorOf(t, text); w.Code != string(capture.CodeTooLarge) || !strings.Contains(w.Next, "MaxResponseBytes") {
		t.Errorf("error %+v", w)
	}
}
