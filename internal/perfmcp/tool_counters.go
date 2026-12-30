package perfmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/dpsoft/perf-agent/internal/capture"
	"github.com/dpsoft/perf-agent/internal/mcpstdio"
)

func (s *Server) countersTool() mcpstdio.Tool {
	return mcpstdio.Tool{
		Name:  "counters",
		Title: "Read a capture's hardware counters",
		Description: s.captureDescription("The hardware counters of a capture taken with pmu among its modes, by the capture id (series/NNN) " +
			"or the job id capture answered: per process, cycles, instructions, cache misses and branch misses, each with its status, " +
			"the raw count, the estimate scaled for multiplexing and its coverage, and the ratios (ipc, cache and branch misses per " +
			"thousand instructions). An event the host cannot count is unavailable with its reason, never 0; an incomplete figure " +
			"missed slices (the loss says which) and cannot be claimed. Counts are charged when a task switches out, so a slice still " +
			"running when counting stopped is in no count."),
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "capture": {"type": "string", "description": "A capture id as series/NNN, or the job id capture answered, of a finished capture."}
  },
  "required": ["capture"],
  "additionalProperties": false
}`),
		Annotations: readOnly,
		Handler:     s.handleCounters,
	}
}

// countersArgs are the counters tool's arguments.
type countersArgs struct {
	Capture string `json:"capture"`
}

// countersResult is the counters document as perf-agent wrote it, with the
// capture it belongs to.
type countersResult struct {
	Capture string `json:"capture"`
	countersDoc
}

// countersNoPMU is the next step for a capture taken without pmu.
const countersNoPMU = "capture again with modes including pmu, then call counters on that capture"

// handleCounters answers a finished capture's counters from its files, as
// its manifest identifies them. Like capture_wait it reads through the
// lookup pool and never takes the engine.
func (s *Server) handleCounters(ctx context.Context, raw json.RawMessage) (mcpstdio.Result, error) {
	if s.captureDisabled != "" {
		return toolError(s.disabledError(), nil), nil
	}
	var a countersArgs
	if err := decodeArgs("counters", raw, &a); err != nil {
		return toolError(invalidArgument(argsNext, "%s", err.Error()), nil), nil
	}
	if a.Capture == "" {
		return toolError(invalidArgument(unknownNext, "counters needs capture"), nil), nil
	}
	if e := bareCaptureID("counters", a.Capture); e != nil {
		return toolError(e, nil), nil
	}
	key := a.Capture
	if j, ok := s.registry.get(key); ok {
		v := j.view()
		if !jobStatus(v.Status).terminal() {
			return toolError(invalidArgument("wait for it with capture_wait, then call counters", "capture %s is still running: it has no counters yet", echo(key)), nil), nil
		}
		if v.ID != "" {
			key = v.ID
		}
	} else if al, ok := s.registry.final(key); ok {
		if al.captureID == "" {
			return endedEarly(al), nil
		}
		key = al.captureID
	}
	if _, _, ok := splitCaptureKey(key); !ok {
		return toolError(unknownCapture(a.Capture, "no job of this server, and no capture id <series>/NNN", unknownNext), nil), nil
	}
	l, ok := s.lookups.get("counters:"+key, func() (any, error) { return s.readCountersOf(key) })
	if !ok {
		return loadingAnswer(a.Capture), nil
	}
	v, ready, err := l.wait(ctx, fromReceipt(ctx, listWaitDefault))
	if ip, ok := errors.AsType[*inProgressError](err); ok {
		return ip.answer(a.Capture, key), nil
	}
	if ce, ok := errors.AsType[*capture.Error](err); ok {
		return toolError(ce, nil), nil
	}
	switch {
	case !ready:
		return loadingAnswer(a.Capture), nil
	case errors.Is(err, errNoCapture):
		return toolError(unknownCapture(key, "no capture of this server's capture directory", unknownNext), nil), nil
	case err != nil:
		return toolError(unknownCapture(key, "its counters cannot be read: "+causeText(err),
			"tell the user: the capture's counters file in the capture directory does not match its manifest or cannot be read"), nil), nil
	}
	out, err := marshal(countersResult{Capture: key, countersDoc: v.(countersDoc)})
	if err != nil {
		return internalError(err), nil
	}
	// The counters are answered whole or not at all: no cut of them keeps
	// a figure an agent could use.
	if max := s.lim.MaxResponseBytes; len(out) > max {
		return toolError(capture.Errorf(capture.CodeTooLarge, "restart perf-agent-mcp with a larger --limit MaxResponseBytes=N",
			"the counters of %s are %d bytes, over MaxResponseBytes=%d", key, len(out), max), nil), nil
	}
	return mcpstdio.Result{Text: string(out)}, nil
}

// readCountersOf reads capture key's manifest, then its counters file
// against the identity the manifest recorded.
func (s *Server) readCountersOf(key string) (any, error) {
	h, err := s.readHistorical(key)
	if err != nil {
		return nil, err
	}
	m := h.m
	if m.Outcome != captureOK {
		return nil, invalidArgument("capture again; a capture that did not complete has no counters",
			"capture %s ended %s, with no counters", key, m.Outcome)
	}
	if !slices.Contains(m.Settings.Modes, string(capture.ModePMU)) {
		return nil, invalidArgument(countersNoPMU, "capture %s was taken with modes %v, without pmu", key, m.Settings.Modes)
	}
	id, _ := parseID(m.ID)
	name := finalName(id, m.Label, capture.PMUFile)
	i := slices.IndexFunc(m.Files, func(f fileIdentity) bool { return f.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("its manifest records no %s", name)
	}
	d, err := s.readCaptureDir()
	if err != nil {
		return nil, err
	}
	defer d.close()
	ser, err := d.openSeries(m.Series)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ser.Close() }()
	return readCounters(ser, m.Files[i])
}
