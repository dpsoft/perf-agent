// When a granted worker sends its health snapshot (gpu_health_v1).
//
// The counters are cumulative, so any one snapshot is the whole story; what
// matters is that a collector that is listening receives one. A collector can
// attach late (the worker initialised before the probe link existed) or
// replace another between two checks, and the producer cannot see the second
// case at all: the receiver reads "enabled" before and after. So besides
// sending on first delivery and on change, the gate sends again every
// kHealthRefreshMs whatever the counters, which bounds how long a new
// collector waits for a snapshot.
//
// Only a worker granted in grant mode runs this. Always-mode, legacy and
// dormant workers never construct a gate and do no health work.
#ifndef PERFAGENT_HEALTH_H
#define PERFAGENT_HEALTH_H

#include <cstdint>

namespace perfagent {

constexpr long kHealthRefreshMs = 5000;

struct HealthCounters {
    uint64_t enable_failed;
    uint64_t enabled;
    uint64_t execs;
    uint64_t zero_time_execs;

    bool operator==(const HealthCounters &o) const {
        return enable_failed == o.enable_failed && enabled == o.enabled && execs == o.execs &&
               zero_time_execs == o.zero_time_execs;
    }
};

// Not thread safe: the caller checks and records from one thread (the
// drain thread, or init before it starts).
class HealthGate {
public:
    // Whether to send `now` at `now_ms` (CLOCK_MONOTONIC milliseconds). An
    // attempt while the receiver is disabled sends nothing and leaves the
    // snapshot pending.
    bool should_emit(bool receiver_enabled, const HealthCounters &now, long now_ms) const {
        if (!receiver_enabled) return false;
        if (!sent_) return true;
        if (!(now == last_)) return true;
        return now_ms - sent_ms_ >= kHealthRefreshMs;
    }

    // Records that `c` was sent at `now_ms`.
    void delivered(const HealthCounters &c, long now_ms) {
        sent_ = true;
        last_ = c;
        sent_ms_ = now_ms;
    }

private:
    bool sent_ = false;
    HealthCounters last_{};
    long sent_ms_ = 0;
};

}  // namespace perfagent

#endif
