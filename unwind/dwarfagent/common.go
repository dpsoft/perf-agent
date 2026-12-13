package dwarfagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/ringbuf"

	"github.com/dpsoft/perf-agent/internal/bpfstack"
	"github.com/dpsoft/perf-agent/internal/perfdata"
	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/pprof"
	"github.com/dpsoft/perf-agent/symbolize"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
	"github.com/dpsoft/perf-agent/unwind/interp"
	"github.com/dpsoft/perf-agent/unwind/procmap"
)

// sampleKey is "(pid, stack hash)" — we dedupe identical stacks
// userspace-side to avoid re-symbolizing the same N-PC chain N times.
// The hash collides at the theoretical FNV rate (not cryptographic);
// collisions conflate counts but don't miss samples.
type sampleKey struct {
	pid  uint32
	hash uint64
}

// sessionObjs is the narrow shape both profile.PerfDwarf and
// profile.OffCPUDwarf satisfy. Lets session work generically without
// importing both concrete types.
type sessionObjs interface {
	Close() error
	RingbufMap() *ebpf.Map
	KernStackmap() *ebpf.Map
	CFIRulesMap() *ebpf.Map
	CFILengthsMap() *ebpf.Map
	PIDMappingsMap() *ebpf.Map
	PIDMappingLengthsMap() *ebpf.Map
}

// session owns everything both dwarfagent.Profiler and
// dwarfagent.OffCPUProfiler share: BPF handle, ehmaps lifecycle
// (TableStore/PIDTracker/MmapWatcher), ringbuf reader, symbolizer,
// shutdown coordination, and the sample aggregation maps.
//
// Each profiler type embeds *session and adds its own attach-specific
// state (per-CPU perf_event fds + links for CPU; one tp_btf link for
// off-CPU) plus a consume-callback that controls how Sample.Value
// aggregates (count++ vs sum+=).
type session struct {
	capture *pprof.CaptureWindow
	pid     int
	tags    []string
	labels  map[string]string
	// logPrefix names this session in log lines ("dwarfagent",
	// "dwarfagent-offcpu"); newSession already takes it, and close() needs
	// it to attribute an interpreter module's counters to the right profiler.
	logPrefix string
	// interpModules are the language unwinders attached to this session's BPF
	// program, if any. Nil when none is registered or when the verifier
	// refused the handoff; every method on a nil *Set is a no-op, so nothing
	// downstream branches on it.
	interpModules *interp.Set
	// interpEnrolled records whether any module recognised the target at all,
	// so close() can decide whether its counters are news or noise.
	interpEnrolled bool
	// interpLazy enrols interpreter processes as they are first sampled, in
	// system-wide mode only (issue #194). Nil otherwise; its methods are
	// no-ops on nil.
	interpLazy *lazyInterp

	objs             sessionObjs
	store            *ehmaps.TableStore
	tracker          *ehmaps.PIDTracker
	watcher          mmapEventSourceCloser
	ringReader       *ringbuf.Reader
	symbolizer       symbolize.Symbolizer
	kernelSymbolizer symbolize.KernelSymbolizer
	resolver         *procmap.Resolver
	warmer           *procmap.Warmer

	stop      chan struct{}
	trackerWG sync.WaitGroup
	readerWG  sync.WaitGroup

	mu         sync.Mutex
	samples    map[sampleKey]uint64
	stacks     map[sampleKey][]interp.Slot
	kernStacks map[sampleKey][]uint64 // kernel IPs per sample key; nil when kernel-stacks disabled

	attachStats attachStats

	// Lazy CFI (mode == ModeLazy) state. Zero-valued in eager modes.
	// missReader is nil when not in lazy mode; the consumeCFIMisses
	// goroutine is only spawned when missReader != nil.
	missReader   *ringbuf.Reader
	drainerWG    sync.WaitGroup
	missCounters missCounters

	perfData *perfdata.Writer // optional, nil when --perf-data-output not set

	// Follow mode (--follow-children); nil otherwise.
	follow   *proctree.Tracker
	follower *sessionFollower
}

// attachStats records the (pidCount, binaryCount) returned by the
// initial AttachAll{Processes,Mappings} call in newSession. Exposed
// via Profiler.AttachStats / OffCPUProfiler.AttachStats. Zero on
// attach failure (the agent still ran in FP-only mode for unattached
// binaries).
type attachStats struct {
	pidCount    int
	binaryCount int
}

// newSession wires up everything shared after BPF is loaded: ehmaps,
// initial attach, MmapWatcher, ringbuf reader, blazesym symbolizer.
// Does NOT start any goroutines, attach the BPF program, or call
// AddPID — those are caller-specific (CPU vs off-CPU differ).
//
// kernelSym resolves kernel-mode addresses for samples that carry a
// valid BPF kernel stack-ID. Callers pass symbolize.NoopKernelSymbolizer{}
// to disable kernel symbolization (the BPF gate
// kernel_stacks_enabled=false makes the userspace lookup a dead branch
// anyway). The session does NOT close the kernel symbolizer — its
// lifecycle is owned by the Agent, same as the user-mode Symbolizer.
//
// On error, every resource newSession allocated is closed. Caller's
// BPF-handle `objs` is NOT closed on error — caller remains responsible
// for it, so its defer-close pattern still works.
//
// follow, when non-nil, is follow mode: nothing is attached up front (the
// tracker's replayed Added covers the root and its existing descendants),
// per-PID CFI is built and installed by a sessionFollower under owner
// epochs, the mmap path is fenced by the same owners, interpreter
// enrolment is lazy and fenced, and every lifecycle detach goes through
// newPIDDetach.
func newSession(objs sessionObjs, pid int, systemWide bool, cpus []uint, tags []string, logPrefix string, hooks *Hooks, mode Mode, labels map[string]string, perfData *perfdata.Writer, sym symbolize.Symbolizer, kernelSym symbolize.KernelSymbolizer, follow *proctree.Tracker) (*session, error) {
	store := ehmaps.NewTableStore(
		objs.CFIRulesMap(), objs.CFILengthsMap(),
	)
	if hooks != nil && hooks.OnCompile != nil {
		store.SetOnCompile(hooks.onCompileFunc())
	}
	tracker := ehmaps.NewPIDTracker(store, objs.PIDMappingsMap(), objs.PIDMappingLengthsMap())
	if hooks != nil && hooks.OnNewExec != nil {
		tracker.SetOnNewExec(hooks.OnNewExec)
	}

	// Attach strategy depends on mode:
	//   ModeLazy + systemWide: ScanAndEnroll (pid_mappings only, no CFI compile).
	//   ModeEager + systemWide: AttachAllProcesses (compile CFI eagerly).
	//   per-PID (always eager): AttachAllMappings.
	// All paths are best-effort; failures fall through to FP-only mode.
	var stats attachStats
	switch {
	case follow != nil:
		// Nothing up front: the tracker's replayed Added builds CFI for the
		// root and every existing descendant, under their owner epochs.
	case mode == ModeLazy && systemWide:
		nPIDs, nTables, err := ehmaps.ScanAndEnroll(tracker)
		if err != nil {
			log.Printf("%s: ScanAndEnroll: %v (falling back to eager)", logPrefix, err)
			// Fallback: today's eager path
			nPIDs, nTables, err = ehmaps.AttachAllProcesses(tracker)
			if err != nil {
				log.Printf("%s: AttachAllProcesses fallback: %v (continuing FP-only)", logPrefix, err)
			}
		}
		log.Printf("%s: enrolled %d binaries across %d PIDs (lazy)", logPrefix, nTables, nPIDs)
		stats.pidCount = nPIDs
		stats.binaryCount = nTables

	case systemWide:
		nPIDs, nTables, err := ehmaps.AttachAllProcesses(tracker)
		if err != nil {
			log.Printf("%s: AttachAllProcesses: %v (continuing; walker uses FP path for unattached binaries)", logPrefix, err)
		} else {
			log.Printf("%s: attached %d distinct binaries across %d PIDs", logPrefix, nTables, nPIDs)
			stats.pidCount = nPIDs
			stats.binaryCount = nTables
		}

	default:
		n, err := ehmaps.AttachAllMappings(tracker, uint32(pid))
		if err != nil {
			log.Printf("%s: AttachAllMappings(pid=%d): %v (continuing; walker uses FP path for unattached binaries)", logPrefix, pid, err)
		} else {
			log.Printf("%s: attached %d binaries from /proc/%d/maps", logPrefix, n, pid)
			stats.pidCount = 1
			stats.binaryCount = n
		}
	}

	// Interpreter frames, per target PID.
	//
	// This runs AFTER the mapping enrolment above and not before: the handoff
	// range a module installs is keyed by table_id, and a table_id only
	// resolves to a PC once that binary has a pid_mappings row. Installed the
	// other way round, the claim would be live for a binary walk_step cannot
	// yet attribute a PC to.
	//
	// Failures here are logged and dropped. An interpreter module that will
	// not attach costs that language's frames; the native walk is untouched,
	// which is the invariant the whole handoff is built around.
	var interpSet *interp.Set
	var interpEnrolled bool
	var interpLazy *lazyInterp
	if d, ok := objs.(interp.Driver); ok {
		set, err := interp.Attach(d)
		if err != nil {
			log.Printf("%s: interpreter frames: %v", logPrefix, err)
		}
		interpSet = set
		logf := func(format string, args ...any) {
			log.Printf("%s: "+format, append([]any{logPrefix}, args...)...)
		}
		// System-wide enrols each process on its first sample rather than
		// every process here at startup: see lazyInterp for why, and #194 for
		// the measurement that made it affordable at all.
		switch {
		case follow != nil && interpSet != nil:
			// Follow mode enrols lazily, on a PID's first sample, behind
			// its owner fence; wired below once the owners exist.
			interpLazy = newLazyInterp(interpSet, logf)
		case systemWide && interpSet != nil:
			interpLazy = newLazyInterp(interpSet, logf)
		case !systemWide && pid > 0:
			interpEnrolled = interpSet.Enroll(uint32(pid), logf)
		}
	}

	var watcher mmapEventSourceCloser
	if systemWide || follow != nil {
		// Follow mode watches the whole host, and the tracker's owner fence
		// drops every event of a PID this session does not own. One watcher
		// per session: Events is one channel consumed by one Run.
		cpuInts := make([]int, 0, len(cpus))
		for _, c := range cpus {
			cpuInts = append(cpuInts, int(c))
		}
		mw, err := ehmaps.NewMultiCPUMmapWatcher(cpuInts)
		if err != nil {
			return nil, fmt.Errorf("multi-cpu mmap watcher: %w", err)
		}
		watcher = mw
	} else {
		w, err := ehmaps.NewMmapWatcher(uint32(pid))
		if err != nil {
			return nil, fmt.Errorf("mmap watcher: %w", err)
		}
		watcher = w
	}

	rd, err := ringbuf.NewReader(objs.RingbufMap())
	if err != nil {
		_ = watcher.Close()
		return nil, fmt.Errorf("ringbuf reader: %w", err)
	}

	var missReader *ringbuf.Reader
	if mode == ModeLazy {
		// Type-assert sessionObjs to access the CFIMissRingbuf accessor
		// added in Task 2. Only PerfDwarf implements it; OffCPUDwarf does not.
		type missMapAccessor interface {
			CFIMissRingbuf() *ebpf.Map
		}
		if a, ok := objs.(missMapAccessor); ok && a.CFIMissRingbuf() != nil {
			mr, err := ringbuf.NewReader(a.CFIMissRingbuf())
			if err != nil {
				_ = rd.Close()
				_ = watcher.Close()
				return nil, fmt.Errorf("cfi miss ringbuf reader: %w", err)
			}
			missReader = mr
		}
	}

	resolver := procmap.NewResolver()
	sess := &session{
		pid:              pid,
		logPrefix:        logPrefix,
		interpModules:    interpSet,
		interpEnrolled:   interpEnrolled,
		interpLazy:       interpLazy,
		tags:             tags,
		labels:           labels,
		objs:             objs,
		store:            store,
		tracker:          tracker,
		watcher:          watcher,
		ringReader:       rd,
		missReader:       missReader,
		symbolizer:       sym,
		kernelSymbolizer: kernelSym,
		resolver:         resolver,
		stop:             make(chan struct{}),
		samples:          map[sampleKey]uint64{},
		attachStats:      stats,
		perfData:         perfData,
		follow:           follow,
	}

	if follow != nil {
		owners := proctree.NewOwners(follow.Current)
		logf := func(format string, args ...any) {
			log.Printf("%s: "+format, append([]any{logPrefix}, args...)...)
		}
		detach := newPIDDetach(tracker, interpSet, interpLazy, resolver, logf)
		sess.follower = newSessionFollower(owners, trackerCFI{t: tracker},
			func(pid uint32) { resolver.Warm(pid) }, detach, follow.CountFailure)
		sess.follower.retire = newPIDRetire(tracker, interpSet, interpLazy, logf)
		tracker.SetExternalLifecycle(ownerFence{owners: owners})
		if interpLazy != nil {
			interpLazy.setAdmit(func(pid uint32) bool { return ownerFence{owners: owners}.Admit(pid) })
			interpLazy.setFence(func(pid uint32) (interp.Fence, proctree.Epoch, bool) {
				_, e, ok := owners.Current(pid)
				if !ok {
					return nil, 0, false
				}
				return func(publish func() error) (bool, error) { return owners.Fenced(pid, e, publish) }, e, true
			})
			interpLazy.setFenced(owners.Fenced)
			interpLazy.setFailure(func() { follow.CountFailure(proctree.SignalInterp) })
		}
		follow.Subscribe(sess.follower)
		return sess, nil
	}

	// Issue #56, and this is the path it was reported on. The unwinder already
	// tracks mappings live — that is what AttachAllProcesses and the mmap
	// watcher above are for — but the pprof resolver is a SEPARATE cache that
	// populates lazily, and its first read happens at collect time. So the
	// tables needed to walk a short-lived process's stack were installed while
	// it lived, and then every frame that walk produced resolved to nothing.
	//
	// The observed failure was a system-wide capture in which every sampled
	// frame landed on the default anonymous mapping.
	if systemWide {
		sess.warmer = procmap.NewWarmer(resolver, 0)
		sess.warmer.Start()
	} else if pid > 0 {
		resolver.Warm(uint32(pid))
	}
	return sess, nil
}

// runTracker starts the background goroutine that consumes mmap events
// from the watcher and feeds them to the PIDTracker. Call exactly once
// after newSession returns.
func (s *session) runTracker() {
	s.trackerWG.Add(1)
	go func() {
		defer s.trackerWG.Done()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-s.stop
			cancel()
		}()

		observer := func(ev ehmaps.MmapEventRecord) {
			if s.follow != nil {
				// Only invalidate, never populate: publication for a PID
				// belongs to its owner. Exits are the owner's too.
				if ev.Kind == ehmaps.MmapEvent {
					s.resolver.InvalidateAddrCached(ev.PID, ev.Addr)
					s.interpLazy.observe(ev)
				}
				return
			}
			switch ev.Kind {
			case ehmaps.MmapEvent:
				s.resolver.InvalidateAddr(ev.PID, ev.Addr)
			case ehmaps.ExitEvent:
				if ev.TID == ev.PID {
					s.resolver.Invalidate(ev.PID)
				}
			}
			s.interpLazy.observe(ev)
		}
		s.tracker.Run(ctx, s.watcher, observer)
	}()
}

// aggregator is the per-sample callback used by consumeRingbuf.
// CPU passes a function that does `s.samples[key]++`; off-CPU passes a
// function that does `s.samples[key] += sample.Value`. kernelIPs holds
// the resolved kernel-mode IPs (may be empty if --kernel-stacks is off
// or the stack-ID went stale); the aggregator stashes them via
// stashKernelStack so collect() can symbolize them later.
type aggregator func(s *session, sample Sample, kernelIPs []uint64)

// consumeRingbuf runs the ringbuf reader loop until s.stop fires or
// the reader returns ErrClosed. Must be called exactly once in a
// goroutine after newSession + runTracker. Caller is responsible for
// s.readerWG.Add(1) BEFORE spawning the goroutine.
//
// For each sample with a valid BPF kernel stack-ID (sample.KernStack >= 0),
// the loop reads the IPs out of the per-program kern_stackmap and stashes
// them in s.kernStacks keyed by the same sampleKey as the user PCs. The
// stash happens BEFORE the per-mode aggregator (CPU vs off-CPU) runs so
// it sees the kernel IPs alongside the user PC chain. When the BPF gate
// is off the field is -1 and we skip the lookup entirely.
func (s *session) consumeRingbuf(agg aggregator) {
	defer s.readerWG.Done()
	for {
		select {
		case <-s.stop:
			return
		default:
		}
		s.ringReader.SetDeadline(time.Now().Add(200 * time.Millisecond))
		rec, err := s.ringReader.Read()
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			if errors.Is(err, ringbuf.ErrClosed) {
				return
			}
			log.Printf("dwarfagent: ringbuf read: %v", err)
			return
		}
		sample, err := parseSample(rec.RawSample)
		if err != nil {
			log.Printf("dwarfagent: parseSample: %v", err)
			continue
		}
		if len(sample.PCs) == 0 {
			continue
		}
		s.interpLazy.sampled(sample.PID)
		// Kernel-stack lookup gated on the BPF-set stack-ID. The
		// kern_stackmap is shared across all CPUs / samples; the
		// stack-ID identifies a unique IP chain inside the kernel
		// FNV-hashed buffer. Lookup failures (stale ID, map evict)
		// are logged at debug level and fall through to no-kernel.
		var kernelIPs []uint64
		if sample.KernStack >= 0 {
			if kernBytes, err := s.objs.KernStackmap().LookupBytes(uint32(sample.KernStack)); err == nil {
				kernelIPs = bpfstack.ExtractIPs(kernBytes)
			}
		}
		agg(s, sample, kernelIPs)
	}
}

// stashStack stores the decoded frame chain for key if not already stashed.
//
// Decoded, not raw: the pcs[]/tags[] pair is folded into slots once, in the
// aggregator, so collect() cannot symbolize an interpreter frame's words as
// instruction pointers by forgetting to consult the tags (issue #83). There is
// exactly one place that can make that mistake, and it no longer exists.
// Must be called under s.mu.
func (s *session) stashStack(key sampleKey, slots []interp.Slot) {
	if s.stacks == nil {
		s.stacks = map[sampleKey][]interp.Slot{}
	}
	if _, have := s.stacks[key]; !have {
		s.stacks[key] = append([]interp.Slot(nil), slots...)
	}
}

// stashKernelStack stores the kernel IP chain for key if not already
// stashed. No-op when kernelIPs is empty (the common case when kernel
// stacks are disabled or the BPF gate didn't fire). Must be called
// under s.mu.
func (s *session) stashKernelStack(key sampleKey, kernelIPs []uint64) {
	if len(kernelIPs) == 0 {
		return
	}
	if s.kernStacks == nil {
		s.kernStacks = map[sampleKey][]uint64{}
	}
	if _, have := s.kernStacks[key]; !have {
		s.kernStacks[key] = append([]uint64(nil), kernelIPs...)
	}
}

// collect drains accumulated samples, symbolizes them, and writes a
// gzipped pprof to w. sampleType distinguishes CPU vs off-CPU in the
// output. sampleRate is passed through to pprof builders (off-CPU can
// pass 0).
//
// Kernel frames (if --kernel-stacks is on and the stack-ID was valid
// when consumeRingbuf ran) are symbolized via s.kernelSymbolizer and
// merged leaf-first with the user frames — matching the FP profiler's
// shape, which is the order the pprof proto specifies. See #163.
func (s *session) collect(w io.Writer, sampleType pprof.SampleType, sampleRate int) error {
	s.mu.Lock()
	samples := make(map[sampleKey]uint64, len(s.samples))
	stacks := make(map[sampleKey][]interp.Slot, len(s.stacks))
	kernStacks := make(map[sampleKey][]uint64, len(s.kernStacks))
	for k, v := range s.samples {
		samples[k] = v
	}
	for k, v := range s.stacks {
		stacks[k] = v
	}
	for k, v := range s.kernStacks {
		kernStacks[k] = v
	}
	s.mu.Unlock()

	if len(samples) == 0 {
		log.Println("dwarfagent: no samples collected")
		return nil
	}

	builders := pprof.NewProfileBuilders(pprof.BuildersOptions{
		Capture:       s.capture,
		SampleRate:    int64(sampleRate),
		PerPIDProfile: false,
		Comments:      s.tags,
		Resolver:      s.resolver,
		Labels:        s.labels,
	})
	// PIDs already refreshed in this collect pass. Fresh mappings for a live
	// process, the warmed snapshot for one that is gone. Issue #56.
	refreshed := make(map[uint32]struct{}, len(samples))

	for key, val := range samples {
		if _, done := refreshed[key.pid]; !done {
			refreshed[key.pid] = struct{}{}
			s.resolver.Refresh(key.pid)
		}
		frames := symbolizePIDWithKernel(s.symbolizer, s.kernelSymbolizer, key.pid, stacks[key], kernStacks[key])
		sample := pprof.ProfileSample{
			Pid:         key.pid,
			SampleType:  sampleType,
			Aggregation: pprof.SampleAggregated,
			Stack:       frames,
			Value:       val,
		}
		if s.follow != nil {
			sample.Labels = s.follow.SampleLabels(key.pid)
		}
		builders.AddSample(&sample)
	}
	symbolize.LogSymbolizationCost(s.symbolizer, "dwarfagent")

	for _, b := range builders.Builders {
		if _, err := b.Write(w); err != nil {
			return fmt.Errorf("write profile: %w", err)
		}
		break // single non-per-PID profile
	}
	return nil
}

// close tears down shared resources in the correct order: signal stop,
// wait reader goroutine, close reader, close watcher (which closes the
// tracker's event feed), wait tracker goroutine, close symbolizer, close
// BPF objects. Each profiler type wraps this with its own attach-link
// cleanup before delegating here.
//
// Idempotent at the stop-channel level. Returns the first non-nil error
// encountered; subsequent close calls still execute.
func (s *session) close() error {
	// Before the stop channel: the warmer owns a goroutine of its own and
	// Stop joins it, so doing this first keeps the teardown order the same
	// shape as everything else here — signal and join each thing in turn,
	// rather than leaving one running across the rest of the teardown.
	if s.warmer != nil {
		s.warmer.Stop()
	}
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	// Follow mode: every later callback becomes a no-op, and the CFI worker
	// is joined, releasing what it holds, before anything it writes into is
	// closed below.
	if s.follower != nil {
		s.follower.stop()
	}
	s.readerWG.Wait()
	s.drainerWG.Wait()
	_ = s.ringReader.Close()
	if s.missReader != nil {
		_ = s.missReader.Close()
	}
	_ = s.watcher.Close()
	s.trackerWG.Wait()
	if s.resolver != nil {
		s.resolver.Close()
	}
	// One last reading of every attached module's counters before the maps go
	// away with the BPF handle: after objs.Close() they are gone, and a run
	// that walked nothing is exactly the run whose counters need reporting.
	// The lazy enroller first: an enrolment in flight writes into the
	// module's maps, which Close below releases.
	s.interpLazy.close()
	s.interpModules.LogCounters(s.interpEnrolled || s.interpLazy.recognisedAny(), func(format string, args ...any) {
		log.Printf("%s: "+format, append([]any{s.logPrefix}, args...)...)
	})
	_ = s.interpModules.Close()
	// Symbolizer is owned by the Agent; do not close it here.
	return s.objs.Close()
}

// hashStack is hashPCs with the FRAME_TAG_* bytes folded in (issue #83).
//
// The tags are part of what makes a stack a stack: the same 64-bit word is a
// return address in one slot and a code-object pointer in another, and two
// walks whose words agree but whose tags do not are different call paths that
// must not be deduped onto one another. That collision needs a heap address
// to equal a text address to be reachable at all, so this is cheap insurance
// rather than an observed problem — but it is three lines, and the
// alternative is a reader having to reconstruct that argument.
func hashStack(pcs []uint64, tags []uint8) uint64 {
	h := hashPCs(pcs)
	const prime uint64 = 0x100000001b3
	for _, t := range tags {
		h ^= uint64(t)
		h *= prime
	}
	return h
}

// hashPCs is a stable, fast, collision-rare hash over a PC chain —
// FNV-1a byte-wise over all u64s. Used to dedupe identical stacks
// userspace-side so we don't re-symbolize the same chain on every
// sample. Collisions conflate counts but don't miss samples.
func hashPCs(pcs []uint64) uint64 {
	const (
		offset uint64 = 0xcbf29ce484222325
		prime  uint64 = 0x100000001b3
	)
	h := offset
	for _, pc := range pcs {
		for shift := uint(0); shift < 64; shift += 8 {
			h ^= (pc >> shift) & 0xff
			h *= prime
		}
	}
	return h
}

// SetCapture supplies metadata for the next collection; call before Collect.
func (s *session) SetCapture(c pprof.CaptureWindow) { s.capture = &c }

// UnwindTableStats reports the unwind-table tracker's poisoned commits and
// leaked leases.
func (s *session) UnwindTableStats() ehmaps.TrackerStats {
	if s == nil || s.tracker == nil {
		return ehmaps.TrackerStats{}
	}
	return s.tracker.Stats()
}
