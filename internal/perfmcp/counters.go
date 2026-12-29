package perfmcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"syscall"

	"github.com/dpsoft/perf-agent/internal/capture"
)

// The hardware counters document, as perf-agent --pmu-output x.json writes
// it (metrics.PMUJSONExporter). Every number is a pointer, so a field that
// is missing stays missing and is never read as 0.
type countersDoc struct {
	Scope     *string           `json:"scope"`
	WindowNs  *uint64           `json:"window_ns"`
	Excludes  *string           `json:"excludes"`
	Processes []countersProcess `json:"processes"`
	Admitted  *countersBlock    `json:"admitted,omitempty"`
}

type countersProcess struct {
	PID  *uint32 `json:"pid"`
	Comm *string `json:"comm"`
	countersBlock
}

type countersBlock struct {
	Status string                   `json:"status"`
	Loss   *countersLoss            `json:"loss"`
	Events map[string]countersEvent `json:"events"`
	Ratios map[string]countersRatio `json:"ratios"`
}

type countersLoss struct {
	ReadErrors       *uint64 `json:"read_errors"`
	Gaps             *uint64 `json:"gaps"`
	GapEnabledNs     *uint64 `json:"gap_enabled_ns"`
	InsertFailures   *uint64 `json:"insert_failures"`
	FreezeIncomplete *bool   `json:"freeze_incomplete"`
	LiveRead         *bool   `json:"live_read"`
}

type countersEvent struct {
	Status       string   `json:"status"`
	Raw          *uint64  `json:"raw,omitempty"`
	Estimate     *uint64  `json:"estimate,omitempty"`
	Coverage     *float64 `json:"coverage,omitempty"`
	EnabledNs    *uint64  `json:"enabled_ns"`
	RunningNs    *uint64  `json:"running_ns"`
	UnmeasuredNs *uint64  `json:"unmeasured_ns"`
	Reason       string   `json:"reason,omitzero"`
}

type countersRatio struct {
	Status string   `json:"status"`
	Value  *float64 `json:"value"`
}

// The statuses a counter figure has: a measurement over every slice, one
// that missed some, or none at all.
const (
	countersOK          = "ok"
	countersIncomplete  = "incomplete"
	countersUnavailable = "unavailable"
)

// counterEvents are the events of perf-agent's counter group, in order.
var counterEvents = []string{"cycles", "instructions", "cache_misses", "branch_misses"}

// counterRatios are the ratios perf-agent derives, each a numerator and a
// denominator event.
var counterRatios = map[string][2]string{
	"ipc":                      {"instructions", "cycles"},
	"cache_misses_per_kinstr":  {"cache_misses", "instructions"},
	"branch_misses_per_kinstr": {"branch_misses", "instructions"},
}

// maxCountersRead is the most readCounters reads: no capture commits a
// larger counters file.
const maxCountersRead = capture.MaxCountersBytes

// readCounters reads the counters file id names in the series root ser:
// a regular file, never through a symlink, read once and at most
// maxCountersRead bytes, decoded from the very bytes checked against id's
// SHA-256.
func readCounters(ser *os.Root, id fileIdentity) (countersDoc, error) {
	f, err := ser.OpenFile(id.Name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return countersDoc{}, fmt.Errorf("cannot open the counters %s: %w", id.Name, pathless(err))
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return countersDoc{}, fmt.Errorf("cannot stat the counters %s: %w", id.Name, pathless(err))
	}
	if !fi.Mode().IsRegular() {
		return countersDoc{}, fmt.Errorf("the counters %s are not a regular file (%s)", id.Name, describeType(fi.Mode()))
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxCountersRead+1))
	if err != nil {
		return countersDoc{}, fmt.Errorf("cannot read the counters %s: %w", id.Name, pathless(err))
	}
	if int64(len(buf)) > maxCountersRead {
		return countersDoc{}, fmt.Errorf("the counters %s hold over %d bytes, more than perf-agent writes", id.Name, maxCountersRead)
	}
	doc, err := decodeCounters(buf, id.SHA256)
	if err != nil {
		return countersDoc{}, fmt.Errorf("the counters %s: %w", id.Name, err)
	}
	return doc, nil
}

// decodeCounters checks buf against wantSHA256 (hex), then decodes and
// validates that same buffer.
func decodeCounters(buf []byte, wantSHA256 string) (countersDoc, error) {
	sum := sha256.Sum256(buf)
	if got := hex.EncodeToString(sum[:]); got != wantSHA256 {
		return countersDoc{}, fmt.Errorf("SHA-256 %s is not the %s the capture recorded", got, wantSHA256)
	}
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.DisallowUnknownFields()
	var doc countersDoc
	if err := dec.Decode(&doc); err != nil {
		return countersDoc{}, fmt.Errorf("not a counters document: %w", err)
	}
	// More is false before a closing delimiter, so only a second Decode
	// that meets the end proves nothing follows.
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return countersDoc{}, errors.New("not a counters document: something follows the JSON object")
	}
	if err := doc.validate(); err != nil {
		return countersDoc{}, err
	}
	return doc, nil
}

// validate refuses a document in which an unknown could pass for a
// measurement: every rule perf-agent's writer keeps is checked, and the
// error names the first field that breaks one.
func (d *countersDoc) validate() error {
	switch {
	case d.Scope == nil:
		return errors.New("scope is missing")
	case *d.Scope != "process" && *d.Scope != "admitted processes":
		return fmt.Errorf("scope %q is not process or admitted processes", echo(*d.Scope))
	case d.WindowNs == nil:
		return errors.New("window_ns is missing")
	case d.Excludes == nil:
		return errors.New("excludes is missing")
	case d.Processes == nil:
		return errors.New("processes is missing")
	case d.Admitted != nil && *d.Scope != "admitted processes":
		return errors.New("admitted is only in a system-wide document")
	}
	seen := map[uint32]bool{}
	for i, p := range d.Processes {
		path := fmt.Sprintf("processes[%d]", i)
		switch {
		case p.PID == nil:
			return fmt.Errorf("%s.pid is missing", path)
		case seen[*p.PID]:
			return fmt.Errorf("%s.pid %d is listed twice", path, *p.PID)
		case p.Comm == nil:
			return fmt.Errorf("%s.comm is missing", path)
		}
		seen[*p.PID] = true
		if err := p.validate(path); err != nil {
			return err
		}
	}
	if d.Admitted != nil {
		return d.Admitted.validate("admitted")
	}
	return nil
}

func (l *countersLoss) any() bool {
	return *l.ReadErrors > 0 || *l.Gaps > 0 || *l.InsertFailures > 0 || *l.FreezeIncomplete || *l.LiveRead
}

// measured reports whether status is a measurement, complete or not.
func measured(status string) bool { return status == countersOK || status == countersIncomplete }

// worseStatus is the less trustworthy of two measured statuses.
func worseStatus(a, b string) string {
	if a == countersIncomplete || b == countersIncomplete {
		return countersIncomplete
	}
	return countersOK
}

func (b *countersBlock) validate(path string) error {
	if b.Loss == nil {
		return fmt.Errorf("%s.loss is missing", path)
	}
	l := b.Loss
	if l.ReadErrors == nil || l.Gaps == nil || l.GapEnabledNs == nil || l.InsertFailures == nil || l.FreezeIncomplete == nil || l.LiveRead == nil {
		return fmt.Errorf("%s.loss is missing a field", path)
	}
	for name := range b.Events {
		if !slices.Contains(counterEvents, name) {
			return fmt.Errorf("%s.events.%s is not an event perf-agent counts", path, echo(name))
		}
	}
	want := countersUnavailable
	for _, name := range counterEvents {
		e, ok := b.Events[name]
		at := path + ".events." + name
		if !ok {
			return fmt.Errorf("%s is missing", at)
		}
		if err := e.validate(at, l.any()); err != nil {
			return err
		}
		if measured(e.Status) {
			if want == countersUnavailable {
				want = e.Status
			} else {
				want = worseStatus(want, e.Status)
			}
		}
	}
	if b.Status != want {
		return fmt.Errorf("%s.status is %q, but its events make it %q", path, echo(b.Status), want)
	}
	for name, r := range b.Ratios {
		at := path + ".ratios." + name
		ops, ok := counterRatios[name]
		if !ok {
			return fmt.Errorf("%s is not a ratio perf-agent derives", at)
		}
		num, den := b.Events[ops[0]], b.Events[ops[1]]
		switch {
		case !measured(num.Status) || !measured(den.Status):
			return fmt.Errorf("%s is over %s and %s, which are not both measured", at, ops[0], ops[1])
		case *den.Raw == 0:
			return fmt.Errorf("%s divides by a %s count of 0", at, ops[1])
		case r.Status != worseStatus(num.Status, den.Status):
			return fmt.Errorf("%s.status is %q, but its operands make it %q", at, echo(r.Status), worseStatus(num.Status, den.Status))
		case r.Value == nil:
			return fmt.Errorf("%s.value is missing", at)
		case math.IsNaN(*r.Value) || math.IsInf(*r.Value, 0) || *r.Value < 0:
			return fmt.Errorf("%s.value %v is not a finite count ratio", at, *r.Value)
		}
	}
	return nil
}

func (e *countersEvent) validate(at string, lossy bool) error {
	if e.EnabledNs == nil || e.RunningNs == nil || e.UnmeasuredNs == nil {
		return fmt.Errorf("%s is missing enabled_ns, running_ns or unmeasured_ns", at)
	}
	switch e.Status {
	case countersOK, countersIncomplete:
		switch {
		case e.Raw == nil:
			return fmt.Errorf("%s.raw is missing from a measured event", at)
		case e.Estimate == nil:
			return fmt.Errorf("%s.estimate is missing from a measured event", at)
		case e.Coverage == nil:
			return fmt.Errorf("%s.coverage is missing from a measured event", at)
		case math.IsNaN(*e.Coverage) || *e.Coverage < 0 || *e.Coverage > 1:
			return fmt.Errorf("%s.coverage %v is outside [0, 1]", at, *e.Coverage)
		case *e.RunningNs == 0:
			return fmt.Errorf("%s was never on the PMU, so it is not a measurement", at)
		case *e.RunningNs > *e.EnabledNs || *e.UnmeasuredNs > *e.EnabledNs-*e.RunningNs:
			return fmt.Errorf("%s ran or went unmeasured for longer than it was enabled", at)
		case e.Status == countersOK && (lossy || *e.UnmeasuredNs > 0):
			return fmt.Errorf("%s.status is ok despite a loss or an unmeasured slice", at)
		}
	case countersUnavailable:
		switch {
		case e.Raw != nil || e.Estimate != nil || e.Coverage != nil:
			return fmt.Errorf("%s.raw, estimate or coverage is set on an unavailable event", at)
		case e.Reason == "":
			return fmt.Errorf("%s.reason is missing from an unavailable event", at)
		}
	default:
		return fmt.Errorf("%s.status %q is not ok, incomplete or unavailable", at, echo(e.Status))
	}
	return nil
}
