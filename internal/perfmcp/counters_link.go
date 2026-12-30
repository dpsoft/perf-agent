package perfmcp

import (
	"fmt"
	"slices"
	"strings"

	"github.com/dpsoft/perf-agent/internal/capture"
	"github.com/dpsoft/perf-agent/internal/explain"
	"github.com/dpsoft/perf-agent/internal/profilemodel"
)

// notCaptured is why a profile has no counters to check claims against.
const notCaptured = "this profile is not the output of a capture with counters: capture with modes including cpu and pmu, and open its profile"

// counterMatch is a committed capture with counters whose recorded output
// has a profile's bytes.
type counterMatch struct {
	series   string
	capture  string
	counters fileIdentity
}

// countersFor finds the counters of e's profile by its content: the
// captures with pmu whose manifest records an output with the SHA-256 of
// e's bytes. No tag in the profile is read, so a profile that only claims
// a capture gets nothing. The reason is set when the counters are nil.
func (s *Server) countersFor(e *entry) (explain.Counters, string) {
	matches, err := s.counterMatches(e.prof.Digest.String())
	if err != nil {
		return nil, "the capture directory cannot be read: " + causeText(err)
	}
	m, why := pickCounters(matches)
	if why != "" {
		return nil, why
	}
	d, err := s.readCaptureDir()
	if err != nil {
		return nil, "the capture directory cannot be read: " + causeText(err)
	}
	defer d.close()
	ser, err := d.openSeries(m.series)
	if err != nil {
		return nil, fmt.Sprintf("the counters of %s cannot be read: %s", m.capture, causeText(err))
	}
	defer func() { _ = ser.Close() }()
	doc, err := readCounters(ser, m.counters)
	if err != nil {
		return nil, fmt.Sprintf("the counters of %s cannot be read: %s", m.capture, causeText(err))
	}
	return counterFactsOf(doc), ""
}

// counterMatches walks every series' committed manifests for captures
// with pmu that recorded a profile output whose SHA-256 is sum.
func (s *Server) counterMatches(sum string) ([]counterMatch, error) {
	d, err := s.readCaptureDir()
	if err != nil {
		return nil, nil // no capture directory: no capture
	}
	defer d.close()
	names, err := readDirNames(d.root, ".")
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var out []counterMatch
	for _, n := range names {
		if fi, err := d.root.Lstat(n); err != nil || !validSeries(n) || !fi.IsDir() {
			continue
		}
		ser, err := d.openSeries(n)
		if err != nil {
			continue
		}
		files, _ := readDirNames(ser, ".")
		for _, f := range files {
			if _, _, kind, ok := parseName(f); !ok || kind != kindManifest {
				continue
			}
			m, err := readManifest(ser, f)
			if err != nil || m.Outcome != captureOK {
				continue
			}
			if c, ok := matchOf(m, sum); ok {
				out = append(out, c)
			}
		}
		_ = ser.Close()
	}
	return out, nil
}

// matchOf is m's counters when m was taken with pmu and records a profile
// output whose SHA-256 is sum.
func matchOf(m manifest, sum string) (counterMatch, bool) {
	if !slices.Contains(m.Settings.Modes, string(capture.ModePMU)) {
		return counterMatch{}, false
	}
	id, _ := parseID(m.ID)
	var outputs []string
	for _, mode := range modesOf(m) {
		outputs = append(outputs, finalName(id, m.Label, capture.OutputFile(mode)))
	}
	pmu := finalName(id, m.Label, capture.PMUFile)
	var c counterMatch
	found, has := false, false
	for _, f := range m.Files {
		switch {
		case f.Name == pmu:
			c, has = counterMatch{series: m.Series, capture: captureKey(m.Series, m.ID), counters: f}, true
		case slices.Contains(outputs, f.Name) && f.SHA256 == sum:
			found = true
		}
	}
	return c, found && has
}

// pickCounters is the one set of counters the matches agree on. Several
// captures may hold byte-identical profiles; if their counters differ,
// which one the profile measured is unknowable, and none is used.
func pickCounters(matches []counterMatch) (counterMatch, string) {
	if len(matches) == 0 {
		return counterMatch{}, notCaptured
	}
	for _, m := range matches[1:] {
		if m.counters.SHA256 != matches[0].counters.SHA256 {
			var caps []string
			for _, x := range matches {
				caps = append(caps, x.capture)
			}
			return counterMatch{}, "this profile's bytes are the output of several captures with different counters (" +
				strings.Join(caps, ", ") + "), so which counters it goes with is unknowable"
		}
	}
	return matches[0], ""
}

// counterFactsOf states doc's per-process counters as facts: a complete
// measurement as measured (counts raw, rates from the raw counts), an
// incomplete one unavailable with what it missed, an unavailable one with
// its reason.
func counterFactsOf(doc countersDoc) explain.Counters {
	out := explain.Counters{}
	for _, p := range doc.Processes {
		facts := map[string]profilemodel.Fact{}
		missed := lossText(p.Loss)
		for name, e := range p.Events {
			switch e.Status {
			case countersOK:
				facts[name] = profilemodel.CountFact(name, *e.Raw)
			case countersIncomplete:
				facts[name] = profilemodel.CounterUnavailable(name, "incomplete: "+strings.Join(nonEmpty(e.Reason, missed), "; "))
			default:
				facts[name] = profilemodel.CounterUnavailable(name, e.Reason)
			}
		}
		for name, r := range p.Ratios {
			ops := counterRatios[name]
			switch r.Status {
			case countersOK:
				facts[name] = profilemodel.RateFact(name, *p.Events[ops[0]].Raw, *p.Events[ops[1]].Raw)
			default:
				facts[name] = profilemodel.CounterUnavailable(name, "incomplete: its operands "+ops[0]+" and "+ops[1]+" are not both complete")
			}
		}
		out[*p.PID] = facts
	}
	return out
}

// lossText says what a loss missed, "" when nothing.
func lossText(l *countersLoss) string {
	if !l.any() {
		return ""
	}
	s := fmt.Sprintf("%d read errors, %d gaps, %d map insert failures", *l.ReadErrors, *l.Gaps, *l.InsertFailures)
	if *l.FreezeIncomplete {
		s += ", counting may not have stopped before the totals were read"
	}
	if *l.LiveRead {
		s += ", read while still counting"
	}
	return s
}

func nonEmpty(ss ...string) []string {
	return slices.DeleteFunc(ss, func(s string) bool { return s == "" })
}
