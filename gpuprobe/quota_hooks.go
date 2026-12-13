package gpuprobe

import (
	"time"

	"github.com/dpsoft/perf-agent/internal/gpuabi"
	"github.com/dpsoft/perf-agent/internal/gpuquota"
	"github.com/dpsoft/perf-agent/internal/proctree"
)

// quotaHooks is what the consumer's batch path consults in quota mode.
type quotaHooks struct {
	ledger *gpuquota.Ledger
	// keyOf names pid's current followed lifetime; false when it is not
	// followed or the lookup failed.
	keyOf func(pid uint32) (gpuquota.Key, bool)
}

// observeLocked feeds a batch's health evidence to the ledger and reports
// the generation the batch is accounted to and whether that generation may
// get GPU CFI. A valid execution is recorded before the answer, so it can
// adopt an unknown lifetime in the same batch. Registration must then be
// bound to the returned generation. Caller holds the consumer's mu.
func (q *quotaHooks) observeLocked(st *Stats, b batch) (proctree.Gen, bool) {
	k, ok := q.keyOf(b.PID)
	if !ok {
		st.QuotaKeyMisses++
		return proctree.Gen{}, false
	}
	switch b.Kind {
	case kindLaunch:
		q.ledger.LaunchSeen(k)
	case kindExec:
		for _, e := range b.Execs {
			switch {
			case e.StartNs > 0 && e.EndNs > e.StartNs:
				q.ledger.ValidExec(k)
			case e.StartNs == 0 || e.EndNs == 0:
				q.ledger.ZeroTimeExec(k)
			}
		}
	}
	return proctree.Gen{TGID: k.TGID, StartNS: k.StartNS}, q.ledger.CFIAllowed(k)
}

// healthLocked hands a producer's health report to the ledger. Caller holds
// the consumer's mu.
func (q *quotaHooks) healthLocked(pid uint32, h gpuabi.Health) {
	k, ok := q.keyOf(pid)
	if !ok {
		return
	}
	q.ledger.Health(k, gpuquota.HealthCounters{
		EnableFailed: h.EnableFailed,
		Enabled:      h.Enabled,
		Execs:        h.Execs,
		ZeroTime:     h.ZeroTimeExecs,
	})
}

// QuotaConfig turns on --gpu-max-workers for a follow-mode consumer.
type QuotaConfig struct {
	Limit gpuquota.Limit
	// Ledger caps the records the ledger holds (1..65536).
	Ledger int
	// HealthTimeout is T: a granted worker with launches or an enable
	// failure and no valid execution within T is reported unhealthy.
	HealthTimeout time.Duration
}
