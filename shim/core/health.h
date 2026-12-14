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

#include <atomic>
#include <cstdint>

namespace perfagent {

constexpr long kHealthRefreshMs = 5000;

// The longest gap between two health checks while health is on. A drain
// period may be configured much longer (seconds), and the refresh above only
// says when a snapshot is eligible, not when anyone looks.
constexpr uint64_t kHealthCheckNs = 1000000000ull;

// The timer period for a producer: the drain tick as configured, except that
// with health on it never exceeds kHealthCheckNs. The drain keeps its own
// cadence through TickPlan, so only the checks get more frequent. Without
// health the period is exactly what it was.
inline uint64_t health_tick_ns(uint64_t tick_ns, bool health_on) {
    return health_on && tick_ns > kHealthCheckNs ? kHealthCheckNs : tick_ns;
}

// A granted worker's own counts, written from CUPTI's buffer-completed
// threads and read by the timer. The switch is atomic because it is set on
// the init thread while those callbacks may already be running; a worker
// that never enables it pays one relaxed load per kernel record.
class HealthCounts {
public:
    void enable() { on_.store(true, std::memory_order_relaxed); }
    bool on() const { return on_.load(std::memory_order_relaxed); }

    void count_exec(bool zero_time) {
        if (!on()) return;
        execs_.fetch_add(1, std::memory_order_relaxed);
        if (zero_time) zero_time_.fetch_add(1, std::memory_order_relaxed);
    }
    uint64_t execs() const { return execs_.load(std::memory_order_relaxed); }
    uint64_t zero_time() const { return zero_time_.load(std::memory_order_relaxed); }

private:
    std::atomic<bool> on_{false};
    std::atomic<uint64_t> execs_{0};
    std::atomic<uint64_t> zero_time_{0};
};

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
