package gpuprobe

import (
	"github.com/dpsoft/perf-agent/internal/gpuquota"
)

// quotaHooks is what the consumer's batch path consults in quota mode.
type quotaHooks struct {
	ledger *gpuquota.Ledger
	// keyOf names pid's current followed lifetime; false when it is not
	// followed or the lookup failed.
	keyOf func(pid uint32) (gpuquota.Key, bool)
}

// observeLocked feeds a batch's health evidence to the ledger and reports
// whether the batch's process may get GPU CFI. A valid execution is
// recorded before the answer, so it can adopt an unknown lifetime in the
// same batch. Caller holds the consumer's mu.
func (q *quotaHooks) observeLocked(st *Stats, b batch) bool {
	k, ok := q.keyOf(b.PID)
	if !ok {
		st.QuotaKeyMisses++
		return false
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
	return q.ledger.CFIAllowed(k)
}
