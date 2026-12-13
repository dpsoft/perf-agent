package gpuprobe

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/pidfd"
	"github.com/dpsoft/perf-agent/internal/proctree"
)

// ErrQuotaEndpointOwned: quota mode must be the single grant authority for
// its shim, so it refuses to start if it cannot bind both endpoints.
var ErrQuotaEndpointOwned = errors.New("another collector owns the GPU grant or enroll endpoint for this shim")

// Defaults for QuotaConfig fields left zero.
const (
	defaultQuotaLedger        = 4096
	defaultQuotaHealthTimeout = 30 * time.Second
)

// System seams for quota startup, replaced in tests.
var (
	quotaProbe     = pidfd.Probe
	quotaOpenPidfd = pidfd.Open
	quotaMapsShim  = func(pid uint32, dev, ino uint64) (bool, error) {
		return procMapsHaveInode("/proc", pid, dev, ino)
	}
)

// quotaState is a consumer's --gpu-max-workers machinery: the ledger, the
// death watcher, and the two endpoints it owns.
type quotaState struct {
	ledger  *gpuquota.Ledger
	watch   *gpuquota.Watcher
	grant   *grantListener
	enroll  *enrollListener
	hooks   *quotaHooks
	healthT time.Duration

	watchErrors atomic.Uint64

	// finalReport is taken by close once nothing can change the ledger any
	// more; nil before then.
	finalReport atomic.Pointer[gpuquota.Report]
}

// startQuota prepares quota mode for cfg, in the order that makes the cap
// hold across a restart:
//
//  1. prove the kernel operations it depends on (Linux 6.5+);
//  2. bind the grant endpoint, then the enroll endpoint, exclusively;
//  3. charge every followed worker that maps the shim as unknown, watched
//     where a consistent pidfd can be had, before any request is served.
//
// It serves nothing: start does, once the caller is ready. Every failure
// closes whatever was bound and watched.
func startQuota(cfg Config, reg *pidRegistry) (q *quotaState, err error) {
	if cfg.Follow == nil {
		return nil, errors.New("--gpu-max-workers needs --follow-children")
	}
	if err := quotaProbe(); err != nil {
		return nil, fmt.Errorf("--gpu-max-workers needs Linux 6.5 or newer: %w", err)
	}
	qc := *cfg.Quota
	if qc.Ledger <= 0 {
		qc.Ledger = defaultQuotaLedger
	}
	if qc.HealthTimeout <= 0 {
		qc.HealthTimeout = defaultQuotaHealthTimeout
	}

	q = &quotaState{ledger: gpuquota.New(qc.Limit, qc.Ledger), healthT: qc.HealthTimeout}
	defer func() {
		if err != nil {
			_ = q.close()
			q = nil
		}
	}()
	if q.watch, err = gpuquota.NewWatcher(q.ledger.Released, func(k gpuquota.Key, _ error) {
		// Never death: the lifetime stays charged, now unwatched.
		q.watchErrors.Add(1)
		q.ledger.Unwatched(k)
	}); err != nil {
		return q, fmt.Errorf("--gpu-max-workers: %w", err)
	}
	q.watch.Want = q.ledger.WatchFor

	dev, ino, err := enrollShimIdentity(cfg.ShimPath)
	if err != nil {
		return q, err
	}
	if q.grant, err = bindGrantListener(dev, ino, cfg.Follow, q.ledger, q.watch); err != nil {
		return q, fmt.Errorf("%w: %w", ErrQuotaEndpointOwned, err)
	}
	if q.enroll, err = buildEnrollListener(cfg, reg); err != nil {
		return q, fmt.Errorf("%w: %w", ErrQuotaEndpointOwned, err)
	}
	q.enroll.quota, q.enroll.follow = q.ledger, cfg.Follow
	q.hooks = &quotaHooks{ledger: q.ledger, keyOf: func(pid uint32) (gpuquota.Key, bool) {
		g, ok, err := cfg.Follow.Current(pid)
		if err != nil || !ok {
			return gpuquota.Key{}, false
		}
		return gpuquota.Key{TGID: g.TGID, StartNS: g.StartNS}, true
	}}

	if err := q.bootstrap(cfg.Follow, dev, ino, qc.Ledger); err != nil {
		return q, err
	}
	return q, nil
}

// bootstrap charges every followed worker that maps the shim as unknown: a
// previous collector may have granted it, and it may not have loaded CUPTI
// yet. A worker that cannot be classified is charged too; a required charge
// is never dropped to fit the ledger, so a ledger too small fails startup.
func (q *quotaState) bootstrap(follow FollowSource, dev, ino uint64, ledgerCap int) error {
	gens, err := follow.Followed()
	if err != nil {
		return fmt.Errorf("--gpu-max-workers: list the followed processes: %w", err)
	}
	for _, g := range gens {
		cur, ok, err := follow.Current(g.TGID)
		if exhausted(err) {
			return outOfDescriptors(err)
		}
		if err == nil && (!ok || cur != g) {
			continue // an old generation the map still holds, not a live worker
		}
		mapped, merr := quotaMapsShim(g.TGID, dev, ino)
		if exhausted(merr) {
			return outOfDescriptors(merr)
		}
		if merr == nil && !mapped {
			continue
		}
		k := gpuquota.Key{TGID: g.TGID, StartNS: g.StartNS}
		if err := q.ledger.Bootstrap(k, false); err != nil {
			return fmt.Errorf("--gpu-max-workers: the ledger (--gpu-max-workers-ledger=%d) cannot hold every running worker: %w", ledgerCap, err)
		}
		if err := q.watchBootstrapped(follow, g, k); err != nil {
			return err
		}
	}
	return nil
}

// watchBootstrapped attaches a death watch to a bootstrapped worker, only if
// the pidfd provably names generation g: the generation, then the pidfd,
// then the generation again, then the pidfd not yet readable. Otherwise the
// worker stays charged and unwatched. Running out of descriptors fails
// startup, because the set can then not be accounted for.
func (q *quotaState) watchBootstrapped(follow FollowSource, g proctree.Gen, k gpuquota.Key) error {
	fd, err := quotaOpenPidfd(int(g.TGID))
	if exhausted(err) {
		return outOfDescriptors(err)
	}
	if errors.Is(err, unix.ESRCH) {
		// No process holds the number any more: g, current a moment ago,
		// has died. Charging it would hold a slot for the agent's life.
		q.ledger.Released(k)
		return nil
	}
	if err != nil {
		return nil
	}
	again, ok, cerr := follow.Current(g.TGID)
	exited, xerr := pidfd.Exited(fd)
	if exhausted(cerr) || exhausted(xerr) {
		_ = unix.Close(fd)
		return outOfDescriptors(errors.Join(cerr, xerr))
	}
	// Confirmed death of g, whichever process the pidfd names: the one at
	// the number has exited (g itself, or a later holder after g died), or
	// the follow entry for g is gone or replaced (it is deleted at death).
	if (xerr == nil && exited) || (cerr == nil && (!ok || again != g)) {
		_ = unix.Close(fd)
		q.ledger.Released(k)
		return nil
	}
	if cerr != nil || xerr != nil {
		_ = unix.Close(fd)
		return nil
	}
	if err := q.watch.Add(k, fd); err == nil {
		q.ledger.MarkWatched(k)
	} else if exhausted(err) {
		return outOfDescriptors(err)
	}
	return nil
}

// exhausted reports descriptor exhaustion anywhere in err's chain. The
// bootstrap's own pidfds can take the last free descriptor, and every step
// after that (a follow query, a maps read, the watch) can then fail with it:
// that is never an ordinary unwatched worker, because the set can then not
// be accounted for.
func exhausted(err error) bool {
	return err != nil && (errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE))
}

func outOfDescriptors(err error) error {
	return fmt.Errorf("--gpu-max-workers: out of file descriptors while accounting the running workers: %w", err)
}

// cfiAllowedGen is the follower's quota gate.
func (q *quotaState) cfiAllowedGen(g proctree.Gen) bool {
	return q.ledger.CFIAllowed(gpuquota.Key{TGID: g.TGID, StartNS: g.StartNS})
}

// start lifts the barrier: the enroll endpoint, then the grant endpoint,
// begin serving.
func (q *quotaState) start() {
	q.enroll.start()
	q.grant.serve()
}

func (q *quotaState) report() gpuquota.Report {
	r := q.ledger.Snapshot(time.Now(), q.healthT)
	gs := q.grant.snapshot()
	r.GrantRequests, r.GrantDropped, r.GrantMalformed = gs.requests, gs.dropped, gs.malformed
	r.GrantAcceptRetries, r.GrantLastErr = gs.acceptRetries, gs.lastErr
	r.WatchErrors = q.watchErrors.Load()
	return r
}

// close stops both endpoints and the watcher, then takes the final report:
// after them, no grant, enrolment or death can change the ledger. Safe on a
// partly built state, and idempotent.
func (q *quotaState) close() error {
	if q == nil {
		return nil
	}
	var errs []error
	if q.grant != nil {
		errs = append(errs, q.grant.close())
	}
	if q.enroll != nil {
		errs = append(errs, q.enroll.close())
	}
	if q.watch != nil {
		errs = append(errs, q.watch.Close())
	}
	if q.ledger != nil && q.finalReport.Load() == nil {
		r := q.report()
		q.finalReport.Store(&r)
	}
	return errors.Join(errs...)
}

// final is the report taken at close, nil before close.
func (q *quotaState) final() *gpuquota.Report {
	if q == nil {
		return nil
	}
	return q.finalReport.Load()
}
