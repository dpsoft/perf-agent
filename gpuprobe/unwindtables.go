package gpuprobe

import (
	"container/list"
	"errors"
	"log"
	"sync"
	"sync/atomic"

	"github.com/cilium/ebpf"

	"github.com/dpsoft/perf-agent/internal/proctree"
	"github.com/dpsoft/perf-agent/unwind/ehmaps"
	"github.com/dpsoft/perf-agent/unwind/interp"
)

// The walker needs tables before it can walk, and nothing else installs them.
//
// bpf/gpu_usdt.bpf.c drives walk_step from bpf/unwind_common.h. That walker is
// a *hybrid*: for each frame it looks the PC up in `pid_mappings` (keyed by
// pid), and only if it finds a mapping does it consult that binary's
// classification and CFI tables and unwind by DWARF. A miss is not an error -
// walk_step falls through to MODE_FP_SAFE and follows the frame-pointer chain,
// which is exactly the behaviour Phase 4b exists to replace. So a gpuprobe
// consumer that never populates those maps gets frame-pointer stacks and
// reports nothing unusual: the failure is quiet, which is why
// Stats.StacksWalkedNoTables exists.
//
// Note for anyone following the plan text: the walker does NOT consult the
// `pids` map. `pids` is a sampling *filter*, read by bpf/perf_dwarf.bpf.c and
// bpf/offcpu_dwarf.bpf.c to decide whether to sample at all; it is defined in
// unwind_common.h (so it is present in gpuprobe's object) but no gpuprobe
// program reads it - a uprobe on the shim only fires in processes that mapped
// the shim, which is the filter. Populating it here would be dead work. The
// maps that matter are `pid_mappings` / `pid_mapping_lengths` plus the four
// `cfi_*` tables, and they are populated by exactly the same calls the CPU and
// off-CPU DWARF profilers use:
//
//	store   := ehmaps.NewTableStore(cfi_rules, cfi_lengths,
//	                                cfi_classification, cfi_classification_lengths)
//	tracker := ehmaps.NewPIDTracker(store, pid_mappings, pid_mapping_lengths)
//	ehmaps.AttachAllMappings(tracker, pid)   // per binary: ehcompile.Compile + populate
//
// unwind/dwarfagent wraps that in a session with an mmap watcher and, in lazy
// mode, a CFI-miss drainer. gpuprobe reuses the store/tracker/AttachAllMappings
// core and not the session: the session is built around a perf_event sampler's
// lifecycle (its own ringbuf, its own aggregation, its own Collect), none of
// which this consumer has or wants.

// pidRegistrar installs and removes the per-PID CFI tables the BPF walker
// consults. It exists as an interface for one reason: the real implementation
// writes to BPF maps, which needs CAP_BPF, so without a seam every test of
// *when* registration happens would need privileges it should not need.
// ehmapsRegistrar is the real one.
type pidRegistrar interface {
	// Register compiles and installs CFI for every file-backed executable
	// mapping of pid, and returns how many distinct binaries were installed.
	Register(pid uint32) (int, error)
	// Unregister removes pid's mappings and drops its references to the
	// shared CFI tables, evicting any table no other PID still holds.
	Unregister(pid uint32) error
	// RegisterFenced is Register for follow mode: it builds pid's tables
	// off-lock and installs them, and enrols interpreters, only while epoch
	// e still owns pid. A refused fence installs nothing and returns
	// errStaleOwner.
	RegisterFenced(pid uint32, e proctree.Epoch, owners *proctree.Owners) (int, error)
}

// errStaleOwner reports a registration whose PID changed owner while it ran.
// It is not a failure: the new owner registers on its own.
var errStaleOwner = errors.New("gpuprobe: pid changed owner during registration")

// ehmapsRegistrar is the real registrar: unwind/ehmaps, driving
// unwind/ehcompile, over this program's own copies of the walker's maps.
type ehmapsRegistrar struct {
	tracker *ehmaps.PIDTracker
	// interp are the language unwinders attached to gpu_usdt's own walk. A
	// CUDA launch made from Python carries Python frames here because the
	// handoff lives in the walk this program shares with perf_dwarf and
	// offcpu_dwarf -- but only once a module has claimed the producing
	// process. Nothing else populates it on this path.
	//
	// Nil is usable: every method on a nil *interp.Set is a no-op, so a build
	// with no modules registered, or a kernel that refused the handoff, needs
	// no branch here.
	interp gpuInterp
	// interpFail, in follow mode, counts a real interpreter failure of a
	// first attempt; the Set's retry hook counts a later one.
	interpFail func()
	// interpEnrolled records whether any module ever recognised a producer, so
	// Close can tell "this workload had no interpreter in it" from "it had one
	// and the walk found nothing" -- which are the same row of zeroes
	// otherwise.
	interpEnrolled atomic.Bool
}

// newEhmapsRegistrar wires a registrar around a loaded gpu_usdt object. The
// maps come from unwind_common.h, so they are the same six maps perf_dwarf and
// offcpu_dwarf use, and the store/tracker pair is constructed exactly as
// dwarfagent.newSession constructs it. The caller owns the maps; neither the
// store nor the tracker closes them.
// gpuInterp is the part of *interp.Set the registrar drives. Every method on
// a nil *interp.Set is a no-op, so a Set that failed to attach still fits.
type gpuInterp interface {
	Enroll(pid uint32, logf func(string, ...any)) bool
	EnrollFenced(pid uint32, fence interp.Fence, logf func(string, ...any)) interp.EnrollResult
	Detach(pid uint32, logf func(string, ...any))
	LogCounters(enrolled bool, logf func(string, ...any))
	Close() error
	SetRetryFailureHook(fn func(pid uint32, err error))
}

// setInterpFailure routes interpreter failures to fail, once per failure:
// a first attempt's error from enrolInterp, and a retry's from the Set's
// hook. Stale results are filtered before either.
func (r *ehmapsRegistrar) setInterpFailure(fail func()) {
	r.interpFail = fail
	r.interp.SetRetryFailureHook(func(uint32, error) { fail() })
}

// enrolInterp offers pid to the interpreter modules behind fence. A real
// first-attempt error is counted as an interpreter failure; it never fails
// the native CFI registration.
func (r *ehmapsRegistrar) enrolInterp(pid uint32, fence interp.Fence) interp.EnrollResult {
	res := r.interp.EnrollFenced(pid, fence, func(format string, args ...any) {
		log.Printf("gpuprobe: "+format, args...)
	})
	if res.Recognised {
		r.interpEnrolled.Store(true)
	}
	if res.Err != nil && r.interpFail != nil {
		r.interpFail()
	}
	return res
}

func newEhmapsRegistrar(objs *gpuusdtObjects) *ehmapsRegistrar {
	store := ehmaps.NewTableStore(
		objs.CfiRules, objs.CfiLengths,
	)
	set, err := interp.Attach(&gpuDriver{objs: objs})
	if err != nil {
		// One language's frames, not the GPU capture. Logged and dropped.
		log.Printf("gpuprobe: interpreter frames: %v", err)
	}
	return &ehmapsRegistrar{
		tracker: ehmaps.NewPIDTracker(store, objs.PidMappings, objs.PidMappingLengths),
		interp:  set,
	}
}

// gpuDriver adapts the loaded gpu_usdt object to unwind/interp.Driver.
//
// Seven accessors, every one of them a map or a program declared in
// bpf/unwind_record.h or bpf/unwind_common.h. None names a language, and none
// changes when one is added.
type gpuDriver struct{ objs *gpuusdtObjects }

var _ interp.Driver = (*gpuDriver)(nil)

// Flavour is uprobe.multi because that is what gpu_usdt_batch is, and every
// entry of a prog array must share the program type of whatever tail-calls
// into it.
func (d *gpuDriver) Flavour() interp.Flavour          { return interp.FlavourUprobeMulti }
func (d *gpuDriver) WalkerScratchMap() *ebpf.Map      { return d.objs.WalkerScratch }
func (d *gpuDriver) WalkStatesMap() *ebpf.Map         { return d.objs.WalkStates }
func (d *gpuDriver) InterpProgsMap() *ebpf.Map        { return d.objs.InterpProgs }
func (d *gpuDriver) HandoffRangesMap() *ebpf.Map      { return d.objs.HandoffRanges }
func (d *gpuDriver) ResumeStepProgram() *ebpf.Program { return d.objs.InterpResumeStep }
func (d *gpuDriver) ResumeWalkProgram() *ebpf.Program { return d.objs.InterpResumeWalk }

// InterpStatsMap returns the core's per-CPU record of why a handoff did or
// did not happen. Read at shutdown; zero is a signal, not an absence.
func (d *gpuDriver) InterpStatsMap() *ebpf.Map { return d.objs.InterpStats }

// InterpEnabled is true unconditionally here, unlike the DWARF profilers'.
// gpu_usdt is loaded once, without the verifier-rejection retry those two use
// (profile.loadWithInterpGate): the GPU path has no --unwind auto to fall back
// to, so a program the verifier refuses is a hard failure that surfaces at
// load rather than a degraded mode.
func (d *gpuDriver) InterpEnabled() bool { return true }

func (r *ehmapsRegistrar) Register(pid uint32) (int, error) {
	n, err := ehmaps.AttachAllMappings(r.tracker, pid)
	if err != nil {
		return n, err
	}
	// Interpreter frames at the launch site. This is the case the whole
	// design exists for -- a torch/numpy program whose cudaLaunchKernel is
	// reached from Python -- and it gets them from the same handoff the CPU
	// profilers use, so all that is needed here is to offer the process to
	// every registered module.
	//
	// AFTER AttachAllMappings, never before: a handoff range is keyed by
	// table_id, and a table_id only resolves to a PC once that binary has a
	// pid_mappings row.
	//
	// Best-effort and never fatal to CFI registration: a producer whose
	// interpreter cannot be walked must still get native GPU stacks. Every
	// outcome is logged, including the refusals, because "not an interpreted
	// process" and "an interpreter we decline to walk" are different answers
	// to the only question a user with no interpreter frames has.
	if r.interp.Enroll(pid, func(format string, args ...any) {
		log.Printf("gpuprobe: "+format, args...)
	}) {
		r.interpEnrolled.Store(true)
	}
	return n, nil
}

// RegisterFenced builds pid's tables off-lock, installs them only while epoch
// e owns pid, then offers the process to the interpreter modules behind the
// same fence. A refusal at either step publishes nothing more and reports
// errStaleOwner; what was built is released.
func (r *ehmapsRegistrar) RegisterFenced(pid uint32, e proctree.Epoch, owners *proctree.Owners) (int, error) {
	p, err := r.tracker.PrepareAll(pid)
	if err != nil {
		return 0, err
	}
	installed, err := owners.Fenced(pid, e, func() error { return r.tracker.Install(p) })
	if !installed || err != nil {
		_ = p.Release() // a no-op if a poisoned install kept it
		if err != nil {
			return 0, err
		}
		return 0, errStaleOwner
	}
	fence := func(publish func() error) (bool, error) { return owners.Fenced(pid, e, publish) }
	res := r.enrolInterp(pid, fence)
	owned, _ := owners.Fenced(pid, e, func() error { return nil })
	return fencedOutcome(p.Binaries(), res, owned)
}

// fencedOutcome is RegisterFenced's last word: an interpreter enrolment
// refused as stale, or an owner gone by the end, makes the whole
// registration stale; the transition's detach released what it installed.
func fencedOutcome(n int, res interp.EnrollResult, owned bool) (int, error) {
	if res.Stale || !owned {
		return 0, errStaleOwner
	}
	return n, nil
}

// Close reports the handoff counters and then releases the interpreter
// modules.
//
// THE COUNTER LINE IS THE POINT OF THIS BEING HERE. StackInterpFrames == 0 has
// at least three causes on this path -- the handoff never consulted, the tail
// call failing into an empty program-array slot, or the frames lost between
// gpu_stack and the consumer -- and they are three different bugs with three
// different fixes. The six counters separate them in one run; without them
// this path was the only one that could walk an interpreter and say nothing
// about why it did not.
//
// It runs before the modules are released and, crucially, while the maps are
// still open: Consumer.Close brings the registry down before c.objs.
//
// Their BPF objects are separate collections held open for the consumer's
// lifetime; the programs they installed stay live in interp_progs until that
// map goes with the consumer's own objects, which is what keeps a walk in
// flight from tail-calling into a closed program.
func (r *ehmapsRegistrar) Close() error {
	r.interp.LogCounters(r.interpEnrolled.Load(), func(format string, args ...any) {
		log.Printf("gpuprobe: "+format, args...)
	})
	return r.interp.Close()
}

func (r *ehmapsRegistrar) Unregister(pid uint32) error {
	// A module's per-PID record goes with the CFI tables. Those records are
	// keyed by pid and the walk trusts any enabled entry, so leaving one
	// behind means a recycled pid whose new occupant is a different build
	// gets walked with the previous process's offsets -- plausible frames,
	// wrong process. This consumer is long-lived, which is exactly the
	// setting where pids come round again.
	//
	// Done before the CFI detach and reported separately: a failure here must
	// not swallow the tracker's own error, and it is not a reason to skip
	// releasing the tables.
	r.interp.Detach(pid, func(format string, args ...any) {
		log.Printf("gpuprobe: "+format, args...)
	})
	return r.tracker.Detach(pid)
}

// pidRegState is where one PID is in the registration pipeline.
type pidRegState uint8

const (
	// pidPending: the PID has been seen and its registration is queued or
	// running. The walker has no tables for it yet.
	pidPending pidRegState = iota
	// pidReady: AttachAllMappings installed at least one binary. Walks from
	// this PID can use CFI.
	pidReady
	// pidFailed: registration ran and installed nothing (the process exited,
	// /proc was unreadable, or no mapping had usable .eh_frame). Walks stay on
	// the frame-pointer path and are counted, not retried - a retry loop
	// driven by a profiled application's launch rate is a busy loop.
	pidFailed
)

type pidRegEntry struct {
	pid   uint32
	epoch proctree.Epoch // the owner epoch this entry was created under (follow mode)
	state pidRegState
	elem  *list.Element
	// enrolled records that this PID came through the startup rendezvous
	// (enrollListener), i.e. that the producer blocked in its own init
	// waiting for these tables. It exists so a walk that still found no
	// tables can be told apart from one whose process never enrolled at
	// all - see Stats.StacksNoTablesAfterEnroll, which is zero by
	// construction unless the handshake failed to do its job.
	enrolled bool
}

// pidWork is one unit of registrar I/O, handed to the worker goroutine.
type pidWork struct {
	pid   uint32
	epoch proctree.Epoch
	// release inverts the request: tear this PID's tables down instead of
	// installing them.
	release bool
}

// unwindStats is the registry's slice of gpuprobe.Stats. Kept separate so the
// registry can be snapshotted under its own lock.
type unwindStats struct {
	registered           uint64
	failed               uint64
	evicted              uint64
	enrolledEvicted      uint64
	enrolledMarksDropped uint64
	requestsDropped      uint64
	releaseFailed        uint64
	binariesAttached     uint64
	// genMismatch counts quota-mode registrations refused because the owner
	// captured was not the generation that was authorized.
	genMismatch uint64
	lastErr     string
}

// enrollOutcome is what the rendezvous decided for one connecting producer.
type enrollOutcome uint8

const (
	// enrollInstalled: the tables were compiled and installed by this call.
	enrollInstalled enrollOutcome = iota
	// enrollAlreadyHeld: the walker already had tables for this PID, so
	// nothing was recompiled. ehmaps.PIDTracker.Attach accumulates mappings
	// and takes a table reference every time it is called, so a second
	// registration for the same PID would duplicate both.
	enrollAlreadyHeld
	// enrollInFlight: another path (the lazy worker) is registering this PID
	// right now. The producer is released without a promise, because the
	// registry cannot honestly make one.
	enrollInFlight
	// enrollFailed: registration ran and installed nothing.
	enrollFailed
)

// pidRegistry decides which PIDs get CFI tables, and bounds the set.
//
// Two lifecycle points feed it, and they are different on purpose:
//
//   - Config.PID != 0. Attach calls registerNow before the uprobe link exists,
//     so the tables are in place before the probe can fire even once. This is
//     the eager path, and it is what unwind/dwarfagent does for a per-PID
//     profiler (mode is forced to ModeEager there for the same reason).
//
//   - Config.PID == 0 (system-wide, the documented default). The target
//     process may not exist at Attach time - the gate's stub is launched after
//     Attach, because the shim only emits once the uprobe's semaphore says
//     someone is listening. Two things can feed the registry here, and only
//     one of them is in time:
//
//     enroll(), from the startup rendezvous (enroll.go). The producer blocks
//     in its own initialisation - before its first launch, and therefore
//     before its first probe - until this call has installed its tables. This
//     is the #49 fix, and it is the only path that puts tables in the maps
//     before the kernel-side walk needs them.
//
//     note(), on the first batch from a PID. The fallback, for a producer
//     that never reached the rendezvous (it was already running when the
//     consumer attached, or the socket was unavailable). Everything sampled
//     during the compile it starts is walked without tables; that is the
//     ~38% loss issue #49 measured, and it is what Stats.StacksWalkedNoTables
//     still counts, truthfully.
//
// Registration is NOT done on the caller's goroutine in the lazy case. It is
// ehcompile.Compile per binary, and that is not free: measured on this branch,
// /lib64/libc.so.6 takes 4.1ms, libcuda.so.610 takes 77.5ms for 135805 CFI
// entries, and a 147MB libLLVM.so takes 318ms. A real CUDA process maps
// several of those, so registering inline would stall the ringbuf drain for
// hundreds of milliseconds and turn a fixable attribution gap into kernel
// ringbuf overflow (Stats.KernelDropped) - record loss, which is strictly
// worse. A single worker goroutine does the I/O; the drain goroutine only ever
// does O(1) map and list work.
//
// The set is bounded because it is fed by whatever processes a profiled
// machine happens to run. Eviction is LRU on last sighting, not FIFO: the
// oldest *registered* PID on a busy machine is typically the long-running GPU
// process that matters most, whereas the least recently seen one is the one
// that has stopped launching. Every eviction is counted
// (Stats.UnwindPIDsEvicted) and releases its tables, so an evicted PID's
// subsequent walks degrade to frame pointers and say so.
type pidRegistry struct {
	reg      pidRegistrar
	capacity int
	work     chan pidWork
	wg       sync.WaitGroup

	mu    sync.Mutex
	byPID map[uint32]*pidRegEntry
	lru   *list.List // front = most recently seen
	// wasEnrolled remembers PIDs that completed the startup rendezvous and
	// were later evicted from byPID.
	//
	// Without it the enrolled mark dies with the entry, and the one case
	// StacksNoTablesAfterEnroll exists to catch - "we promised a producer its
	// tables and then took them back" - reads as zero while
	// StacksWalkedNoTables climbs. That is this project's signature defect
	// (a counter green exactly when things are worst) inside the counter
	// added to prevent it.
	//
	// Bounded FIFO, same order of size as the registry itself, so it cannot
	// grow with a profiled machine's process churn. The bound's cost is a
	// false NEGATIVE for a PID whose mark has aged out, counted in
	// Stats.UnwindEnrolledMarksDropped so the under-report is never silent;
	// PID recycling can produce a false POSITIVE, which UnwindEnrolledPIDsEvicted
	// is the cross-check for. See rememberEnrolledLocked for why it fills per
	// enrolment rather than per eviction.
	wasEnrolled     map[uint32]struct{}
	wasEnrolledFIFO *list.List
	// wasEnrolledCap bounds it. Deliberately larger than the registry's own
	// capacity: the set is fed once per ENROLMENT and once per eviction of an
	// enrolled PID, so sizing it equal to the LRU made the two churn against
	// each other and aged marks out roughly twice as fast as evictions
	// happened. A multiple leaves an evicted PID's mark comfortably alive
	// while it is the thing the counter needs to see.
	wasEnrolledCap int
	stats          unwindStats
	closed         bool

	// Follow mode. owners fences every publication and release by epoch;
	// detach is what a transition runs, synchronously under the owner lock
	// (the consumer's detachGPU); fail counts a real registration failure.
	owners *proctree.Owners
	detach func(pid uint32)
	fail   func()

	// Test seams: after a request took its owner, and after a registration
	// returned but before its completion is recorded.
	afterOwnerFor  func(pid uint32)
	beforeComplete func(pid uint32)
}

// setOwners puts the registry in follow mode. Call before any registration.
func (r *pidRegistry) setOwners(owners *proctree.Owners, fail func()) {
	r.owners = owners
	r.fail = fail
	if r.detach == nil {
		r.detach = r.detachPID
	}
}

// detachPID drops pid's entry and releases its tables. It runs as the
// owner transition's detach, under the owner lock, so a new owner never
// coexists with the old one's tables.
func (r *pidRegistry) detachPID(pid uint32) {
	r.mu.Lock()
	if e, ok := r.byPID[pid]; ok {
		r.lru.Remove(e.elem)
		delete(r.byPID, pid)
	}
	r.mu.Unlock()
	if err := r.reg.Unregister(pid); err != nil {
		r.mu.Lock()
		r.stats.releaseFailed++
		r.stats.lastErr = err.Error()
		r.mu.Unlock()
	}
}

// ownerFor is the one owner path for every registration entry point: it
// reads the kernel's current generation of pid and adopts it under one hold
// of the owner lock, running detach for a previous owner. Outside follow
// mode every PID is its own owner. Never call it holding r.mu: a
// transition's detach takes r.mu under the owner lock.
func (r *pidRegistry) ownerFor(pid uint32) (proctree.Epoch, bool) {
	return r.ownerForGen(pid, nil)
}

// ownerForGen is ownerFor for a caller that was authorized for one
// generation (quota mode): the owner it captures must be exactly want, or
// nothing is registered. Without this, a number that changed hands between
// the authorization and the capture would register the new lifetime on the
// old one's grant.
func (r *pidRegistry) ownerForGen(pid uint32, want *proctree.Gen) (proctree.Epoch, bool) {
	if r.owners == nil {
		return 0, true
	}
	e, g, ok, err := r.owners.AcquireCurrent(pid, func() { r.detach(pid) })
	if err == nil && ok && want != nil && g != *want {
		r.mu.Lock()
		r.stats.genMismatch++
		r.mu.Unlock()
		return 0, false
	}
	if err != nil {
		if r.fail != nil {
			r.fail()
		}
		return 0, false
	}
	if r.afterOwnerFor != nil {
		r.afterOwnerFor(pid)
	}
	return e, ok
}

// underOwner runs fn under pid's owner lock while epoch e still owns pid, and
// reports whether it ran. Every registry publication and completion in follow
// mode goes through it, so nothing is published for an owner that is no
// longer current. Outside follow mode it runs fn.
func (r *pidRegistry) underOwner(pid uint32, e proctree.Epoch, fn func()) bool {
	if r.owners == nil {
		fn()
		return true
	}
	ran, _ := r.owners.Fenced(pid, e, func() error { fn(); return nil })
	return ran
}

// unregisterCounted is Unregister with its failure counted. Callers inside
// underOwner use it directly: they already hold the owner lock.
func (r *pidRegistry) unregisterCounted(pid uint32) {
	if err := r.reg.Unregister(pid); err != nil {
		r.mu.Lock()
		r.stats.releaseFailed++
		r.stats.lastErr = err.Error()
		r.mu.Unlock()
	}
}

// register runs the registrar for pid under epoch e.
func (r *pidRegistry) register(pid uint32, e proctree.Epoch) (int, error) {
	if r.owners == nil {
		return r.reg.Register(pid)
	}
	return r.reg.RegisterFenced(pid, e, r.owners)
}

// release unregisters pid's tables if epoch e still owns it, so a release
// queued for an old owner never removes a newer owner's tables.
func (r *pidRegistry) release(pid uint32, e proctree.Epoch) error {
	if r.owners == nil {
		return r.reg.Unregister(pid)
	}
	_, err := r.owners.Fenced(pid, e, func() error { return r.reg.Unregister(pid) })
	return err
}

const (
	// defaultUnwindPIDCapacity bounds how many PIDs hold CFI tables at once.
	// A ceiling, not a dial: the walker's own pid_mappings map holds 4096
	// PIDs and cfi_rules 1024 distinct binaries (bpf/unwind_common.h), and a
	// machine running 128 distinct GPU processes concurrently is already well
	// past what a sampled profiler is sized for. Each entry costs one
	// pid_mappings inner array (256 rows) plus a reference on each binary's
	// shared CFI table, so the real memory is dominated by the distinct
	// binaries, which PIDs share.
	defaultUnwindPIDCapacity = 128

	// enrolledMarkOvercommit sizes the evicted-enrolment memory relative to
	// the PID capacity. See pidRegistry.wasEnrolledCap: at 1x the set churned
	// against the LRU itself and dropped marks about twice as fast as
	// evictions occurred, which is under-reporting in the one counter that
	// must not under-report silently. Four PIDs' worth of marks per tracked
	// PID is a few kilobytes at the default capacity.
	enrolledMarkOvercommit = 4

	// unwindWorkDepth is the registrar work queue. Requests are one per
	// distinct PID, not one per record, so this is deep enough to absorb a
	// burst of new processes while the worker is inside a 300ms compile. A
	// full queue is counted (Stats.UnwindRequestsDropped) and the PID is
	// forgotten so its next batch retries, rather than pinning a slot that
	// would never be filled.
	unwindWorkDepth = 256
)

func newPIDRegistry(reg pidRegistrar, capacity int) *pidRegistry {
	if capacity <= 0 {
		capacity = defaultUnwindPIDCapacity
	}
	r := &pidRegistry{
		reg:             reg,
		capacity:        capacity,
		work:            make(chan pidWork, unwindWorkDepth),
		byPID:           map[uint32]*pidRegEntry{},
		lru:             list.New(),
		wasEnrolled:     map[uint32]struct{}{},
		wasEnrolledFIFO: list.New(),
		wasEnrolledCap:  capacity * enrolledMarkOvercommit,
	}
	r.wg.Add(1)
	go r.run()
	return r
}

// note records that a batch arrived from pid and returns whether the walker
// already has tables for it. First sighting of an unknown PID queues its
// registration; every sighting refreshes its LRU position.
//
// It is called from Consumer.applyBatch, on the goroutine draining the
// ringbuf, once per batch. Outside follow mode it is O(1) and never blocks.
// In follow mode it first asks the tracker who owns pid, an authoritative
// query of a few syscalls (about 4 us, BenchmarkCurrent), which at the
// shim's 100 ms drain cadence is a few hundred per second at most.
//
// A nil registry (every unit test that builds a Consumer directly, and any
// build where registration could not be set up) answers "no tables", which is
// the truth and makes StacksWalkedNoTables count rather than lie.
func (r *pidRegistry) note(pid uint32) bool { return r.noteWith(pid, nil) }

// noteGen is note for one authorized generation: nothing is queued unless
// the owner it captures is gen. See ownerForGen.
func (r *pidRegistry) noteGen(pid uint32, gen proctree.Gen) bool { return r.noteWith(pid, &gen) }

func (r *pidRegistry) noteWith(pid uint32, want *proctree.Gen) bool {
	if r == nil || pid == 0 {
		return false
	}
	// In follow mode the owner is taken on every batch: a cached entry may
	// belong to an earlier lifetime of the PID that no lifecycle callback
	// has retired yet. Outside follow mode this is free.
	epoch, followed := r.ownerForGen(pid, want)
	if !followed {
		return false
	}
	var ready bool
	r.underOwner(pid, epoch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		ready = r.noteLocked(pid, epoch)
	})
	return ready
}

// noteLocked is note's bookkeeping, under the owner fence (follow mode) and
// mu. An entry of another epoch is older than the current owner's and is
// replaced.
func (r *pidRegistry) noteLocked(pid uint32, epoch proctree.Epoch) bool {
	if e, ok := r.byPID[pid]; ok {
		if e.epoch == epoch {
			r.lru.MoveToFront(e.elem)
			return e.state == pidReady
		}
		r.lru.Remove(e.elem)
		delete(r.byPID, pid)
	}
	if r.closed {
		return false
	}
	e := &pidRegEntry{pid: pid, epoch: epoch, state: pidPending, enrolled: r.wasEnrolledLocked(pid)}
	e.elem = r.lru.PushFront(e)
	r.byPID[pid] = e
	r.evictLocked()
	if !r.enqueueLocked(pidWork{pid: pid, epoch: epoch}) {
		r.stats.requestsDropped++
		// Forget the placeholder: a pending entry whose work was never queued
		// would occupy a bounded slot forever and never become ready. Dropping
		// it means the next batch from this PID tries again.
		r.lru.Remove(e.elem)
		delete(r.byPID, pid)
	}
	return false
}

// evictLocked trims the set back to capacity, oldest sighting first. Caller
// holds mu.
func (r *pidRegistry) evictLocked() {
	for r.lru.Len() > r.capacity {
		back := r.lru.Back()
		if back == nil {
			return
		}
		ve, _ := back.Value.(*pidRegEntry)
		r.lru.Remove(back)
		if ve == nil {
			continue
		}
		delete(r.byPID, ve.pid)
		r.stats.evicted++
		if ve.enrolled {
			// A producer we released on the promise that its tables were
			// installed, whose tables we are now taking back. Counted, and
			// remembered, so its next tableless walk is not read as an
			// ordinary startup transient.
			r.stats.enrolledEvicted++
			r.rememberEnrolledLocked(ve.pid)
		}
		// Only a PID that actually holds tables has anything to release. A
		// pending one is handled by the worker, which finds it gone and
		// releases whatever it just installed (see run).
		if ve.state == pidReady && !r.enqueueLocked(pidWork{pid: ve.pid, epoch: ve.epoch, release: true}) {
			r.stats.requestsDropped++
		}
	}
}

// enqueueLocked hands one request to the worker without ever blocking. Caller
// holds mu; a non-blocking send cannot deadlock against the worker, which
// takes mu only after its I/O has finished.
func (r *pidRegistry) enqueueLocked(w pidWork) bool {
	if r.closed {
		return false
	}
	select {
	case r.work <- w:
		return true
	default:
		return false
	}
}

// registerNow installs pid's tables synchronously and records the outcome. Used
// only by the eager path (Config.PID != 0), where the point is that the tables
// exist before the uprobe link does. Returns what the registrar returned so
// Attach can decide whether to care; it never fails the attach - a consumer
// without CFI tables still profiles, with frame-pointer stacks, and says so.
func (r *pidRegistry) registerNow(pid uint32) (int, error) {
	if r == nil || pid == 0 {
		return 0, nil
	}
	epoch, followed := r.ownerFor(pid)
	if !followed {
		return 0, nil
	}
	n, err := r.register(pid, epoch)
	if r.beforeComplete != nil {
		r.beforeComplete(pid)
	}
	if errors.Is(err, errStaleOwner) {
		return 0, err
	}
	completed := r.underOwner(pid, epoch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		e, ok := r.byPID[pid]
		if ok && e.epoch != epoch {
			r.lru.Remove(e.elem) // an older owner's entry
			ok = false
		}
		if !ok {
			e = &pidRegEntry{pid: pid, epoch: epoch, state: pidPending, enrolled: r.wasEnrolledLocked(pid)}
			e.elem = r.lru.PushFront(e)
			r.byPID[pid] = e
		}
		r.recordLocked(e, epoch, n, err)
		r.evictLocked()
	})
	if !completed {
		return 0, errStaleOwner // the transition's detach released what was built
	}
	return n, err
}

// wasEnrolledLocked reports whether pid completed the rendezvous before it was
// evicted. Caller holds mu.
func (r *pidRegistry) wasEnrolledLocked(pid uint32) bool {
	_, ok := r.wasEnrolled[pid]
	return ok
}

// rememberEnrolledLocked records a PID's rendezvous so the mark can outlive
// its registry entry. Bounded FIFO. Caller holds mu.
//
// Note that it fills once per ENROLMENT, not once per eviction: enroll()
// records the PID before it starts compiling, because that entry can be
// evicted while its tables are still being built and the mark has to survive
// that. So the set holds the last `capacity` enrolled PIDs, and a mark ages
// out after `capacity` further enrolments rather than after `capacity`
// evictions. Every mark that falls off the end is counted
// (Stats.UnwindEnrolledMarksDropped): the consequence is that
// StacksNoTablesAfterEnroll under-reports for that PID, and a silent
// under-report in this particular counter is exactly the failure it exists
// to prevent.
func (r *pidRegistry) rememberEnrolledLocked(pid uint32) {
	if _, ok := r.wasEnrolled[pid]; ok {
		return
	}
	r.wasEnrolled[pid] = struct{}{}
	r.wasEnrolledFIFO.PushFront(pid)
	for r.wasEnrolledFIFO.Len() > r.wasEnrolledCap {
		back := r.wasEnrolledFIFO.Back()
		if back == nil {
			return
		}
		r.wasEnrolledFIFO.Remove(back)
		if old, ok := back.Value.(uint32); ok {
			delete(r.wasEnrolled, old)
			r.stats.enrolledMarksDropped++
		}
	}
}

// enroll installs pid's tables for the startup rendezvous and reports what it
// found. Called on the enrollListener's goroutine, with a producer blocked in
// its own initialisation waiting for the answer, which is the whole point:
// the compile happens while nothing has launched yet.
//
// Not the same call as registerNow, for two reasons that both bite:
//
//   - It claims the registry entry BEFORE the compile, so a batch that
//     arrives mid-compile (Consumer.applyBatch -> note) sees a known PID and
//     does not queue a second registration for it. Two registrations for one
//     PID would duplicate its pid_mappings rows and double the reference it
//     holds on every shared CFI table.
//   - It never recompiles a PID the walker already has tables for. Repeat
//     connections - a producer that re-enrolls, or anything else that reaches
//     the socket - therefore cost a map lookup, not a libcuda compile.
//
// The entry is marked enrolled either way, so a later walk that still finds
// no tables is counted as the contradiction it is.
func (r *pidRegistry) enroll(pid uint32) (enrollOutcome, error) { return r.enrollWith(pid, nil) }

// enrollGen is enroll for one authorized generation. See ownerForGen.
func (r *pidRegistry) enrollGen(pid uint32, gen proctree.Gen) (enrollOutcome, error) {
	return r.enrollWith(pid, &gen)
}

func (r *pidRegistry) enrollWith(pid uint32, want *proctree.Gen) (enrollOutcome, error) {
	if r == nil || pid == 0 {
		return enrollFailed, errors.New("gpuprobe: no unwind registry")
	}
	epoch, followed := r.ownerForGen(pid, want)
	if !followed {
		return enrollFailed, errors.New("gpuprobe: pid is not followed, or not the authorized generation")
	}
	var (
		done    bool
		outcome enrollOutcome
		oerr    error
	)
	published := r.underOwner(pid, epoch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.closed {
			done, outcome, oerr = true, enrollFailed, errors.New("gpuprobe: consumer is closing")
			return
		}
		if e, ok := r.byPID[pid]; ok {
			if e.epoch == epoch {
				e.enrolled = true
				r.lru.MoveToFront(e.elem)
				done = true
				switch e.state {
				case pidReady:
					outcome = enrollAlreadyHeld
				case pidPending:
					outcome = enrollInFlight
				default:
					outcome, oerr = enrollFailed, errors.New("gpuprobe: registration already failed for this pid")
				}
				return
			}
			r.lru.Remove(e.elem) // an older owner's entry
			delete(r.byPID, pid)
		}
		e := &pidRegEntry{pid: pid, epoch: epoch, state: pidPending, enrolled: true}
		e.elem = r.lru.PushFront(e)
		r.byPID[pid] = e
		// Recorded before the compile, not after: this entry can be evicted
		// while its tables are still being built, and the mark has to
		// outlive it.
		r.rememberEnrolledLocked(pid)
		r.evictLocked()
	})
	if !published {
		return enrollFailed, errStaleOwner
	}
	if done {
		return outcome, oerr
	}

	n, err := r.register(pid, epoch)
	if errors.Is(err, errStaleOwner) {
		return enrollFailed, err
	}

	var evictedMidFlight bool
	completed := r.underOwner(pid, epoch, func() {
		r.mu.Lock()
		cur := r.byPID[pid]
		r.recordLocked(cur, epoch, n, err)
		// The bound pushed this PID out while its tables were being
		// compiled; same hazard, and same remedy, as the worker's arm.
		evictedMidFlight = (cur == nil || cur.epoch != epoch) && err == nil && n > 0
		r.mu.Unlock()
		if evictedMidFlight {
			r.unregisterCounted(pid)
		}
	})
	if !completed {
		return enrollFailed, errStaleOwner
	}
	if evictedMidFlight {
		return enrollFailed, errors.New("gpuprobe: pid evicted while its tables were compiling")
	}
	if err != nil {
		return enrollFailed, err
	}
	if n == 0 {
		return enrollFailed, errors.New("gpuprobe: no binary with usable .eh_frame")
	}
	return enrollInstalled, nil
}

// enrolled reports whether pid went through the startup rendezvous. Used only
// to make StacksNoTablesAfterEnroll mean what it says; see pidRegEntry.
func (r *pidRegistry) enrolled(pid uint32) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.byPID[pid]; ok {
		return e.enrolled
	}
	// Not tracked right now, but it may have been evicted after a successful
	// rendezvous - which is precisely the case this counter must not miss.
	return r.wasEnrolledLocked(pid)
}

// recordLocked folds one registration outcome into the entry and the counters.
// Caller holds mu. e may be nil when the entry was evicted while the worker was
// compiling.
//
// In follow mode a result applies only to the entry of the epoch it was built
// for: a stale result neither marks a newer entry ready or failed nor erases
// it, and a refused (stale) registration is not a failure.
func (r *pidRegistry) recordLocked(e *pidRegEntry, epoch proctree.Epoch, n int, err error) {
	if errors.Is(err, errStaleOwner) {
		return
	}
	if r.owners != nil && e != nil && e.epoch != epoch {
		e = nil
	}
	if err != nil || n == 0 {
		if r.fail != nil && err != nil {
			r.fail()
		}
		r.stats.failed++
		if err != nil {
			// Why, not just how many: a registration that fails because the
			// process already exited and one that fails because /proc is
			// unreadable are different problems, and a bare count cannot tell
			// them apart. Same reasoning as decodeFailureTable.
			r.stats.lastErr = err.Error()
		}
		if e != nil {
			e.state = pidFailed
		}
		return
	}
	r.stats.registered++
	r.stats.binariesAttached += uint64(n)
	if e != nil {
		e.state = pidReady
	}
}

// run is the worker: one goroutine, all the registrar I/O. Ends when close
// closes the work channel.
func (r *pidRegistry) run() {
	defer r.wg.Done()
	for w := range r.work {
		if w.release {
			if err := r.release(w.pid, w.epoch); err != nil {
				r.mu.Lock()
				r.stats.releaseFailed++
				r.stats.lastErr = err.Error()
				r.mu.Unlock()
			}
			continue
		}
		n, err := r.register(w.pid, w.epoch)
		// Refused: the transition's detach already released this owner's
		// state, and the new owner registers on its own.
		r.underOwner(w.pid, w.epoch, func() {
			r.mu.Lock()
			e := r.byPID[w.pid]
			r.recordLocked(e, w.epoch, n, err)
			evictedMidFlight := (e == nil || e.epoch != w.epoch) && err == nil && n > 0
			r.mu.Unlock()
			if evictedMidFlight {
				// The bound pushed this PID out while its tables were being
				// compiled. Nothing will ever release them otherwise, and
				// the whole point of the bound is that nothing accumulates.
				r.unregisterCounted(w.pid)
			}
		})
	}
}

// ready reports whether the walker has tables for pid *right now*.
//
// Consumer.resolveStackLocked uses it to tell "no tables yet for this PID" from
// "tables exist and the walk still could not use them". The answer is a lower
// bound on the first of those, and deliberately so: an entry only ever moves
// from pending to ready, never back, so "not ready now" proves "not ready when
// the walk ran", while "ready now" may cover a walk that ran a moment before
// registration completed. The error is therefore always in the direction of
// under-counting StacksWalkedNoTables, never of claiming tables were missing
// when they were not.
func (r *pidRegistry) ready(pid uint32) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byPID[pid]
	return ok && e.state == pidReady
}

// snapshotTracked is the tracked-PID gauge on its own, for tests that need to
// observe the moment an entry is claimed.
func (r *pidRegistry) snapshotTracked() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byPID)
}

// snapshot returns the registry's counters plus the current tracked-PID gauge.
func (r *pidRegistry) snapshot() (unwindStats, int) {
	if r == nil {
		return unwindStats{}, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats, len(r.byPID)
}

// close stops the worker and waits for any registration still running.
//
// The wait is not optional and it is not cosmetic: the worker writes to the BPF
// maps, and Consumer.Close closes those maps immediately afterwards. Returning
// before the worker is done would let a compile finish writing into closed file
// descriptors. Waiting can take as long as one binary's compile (hundreds of
// milliseconds for something libcuda-sized), which is the right trade against
// tearing down maps underneath a live writer.
func (r *pidRegistry) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	close(r.work)
	r.mu.Unlock()
	r.wg.Wait()
	// Optional so the test fake needs no method it has no use for: the only
	// registrar with anything to release is the real one.
	if c, ok := r.reg.(interface{ Close() error }); ok {
		_ = c.Close()
	}
}

// unwindTableStats reports the CFI tracker's poisoned commits and leaked
// leases; zero for a registrar without one.
func (r *pidRegistry) unwindTableStats() ehmaps.TrackerStats {
	if r == nil {
		return ehmaps.TrackerStats{}
	}
	if er, ok := r.reg.(*ehmapsRegistrar); ok && er.tracker != nil {
		return er.tracker.Stats()
	}
	return ehmaps.TrackerStats{}
}
