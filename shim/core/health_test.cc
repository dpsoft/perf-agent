// When a granted worker's health snapshot goes out: on first delivery, on
// change, and every kHealthRefreshMs regardless, only while the receiver is
// enabled.
#include "health.h"
#include "tickplan.h"

#include <cassert>
#include <cstdio>
#include <atomic>
#include <chrono>
#include <thread>

using perfagent::HealthCounters;
using perfagent::HealthGate;
using perfagent::kHealthRefreshMs;

int main() {
    const HealthCounters c1{1, 2, 3, 4};
    const HealthCounters c2{1, 2, 4, 4};

    // ---- pending_until_enabled ------------------------------------------
    {
        HealthGate g;
        assert(!g.should_emit(false, c1, 0) && "a disabled receiver gets nothing");
        assert(g.should_emit(true, c1, 10) && "the pending snapshot goes out once enabled");
        g.delivered(c1, 10);
        assert(!g.should_emit(true, c1, 20) && "unchanged and recent: nothing");
    }

    // ---- refresh_without_disabled_observation ----------------------------
    // Collector A detaches and B attaches between two checks: the gate never
    // sees "disabled" and the counters do not change, yet B must get a
    // snapshot within the refresh interval.
    {
        HealthGate g;
        assert(g.should_emit(true, c1, 0));
        g.delivered(c1, 0);
        assert(!g.should_emit(true, c1, kHealthRefreshMs - 1));
        assert(g.should_emit(true, c1, kHealthRefreshMs));
        g.delivered(c1, kHealthRefreshMs);
        assert(!g.should_emit(true, c1, kHealthRefreshMs + 1));
    }

    // ---- emits_on_change -------------------------------------------------
    {
        HealthGate g;
        assert(g.should_emit(true, c1, 0));
        g.delivered(c1, 0);
        assert(g.should_emit(true, c2, 1) && "a changed counter goes out at once");
        g.delivered(c2, 1);
        assert(!g.should_emit(true, c2, 2));
        // A change while disabled waits for the receiver, then goes out.
        assert(!g.should_emit(false, c1, 3));
        assert(g.should_emit(true, c1, 4));
    }

    // ---- the timer period: never past a second while health is on -------
    {
        using perfagent::health_tick_ns;
        assert(health_tick_ns(100000000ull, false) == 100000000ull);
        assert(health_tick_ns(10000000000ull, false) == 10000000000ull && "no change without health");
        assert(health_tick_ns(10000000000ull, true) == perfagent::kHealthCheckNs);
        assert(health_tick_ns(100000000ull, true) == 100000000ull && "a faster tick stays");
        // A 10 s drain on a 1 s health tick still drains every 10 s.
        const uint64_t drain = 10000000000ull, tick = health_tick_ns(drain, true);
        perfagent::TickPlan plan(perfagent::drain_limit_ns(drain, tick));
        plan.start(0);
        unsigned drains = 0;
        for (uint64_t t = tick; t <= 30 * tick; t += tick) drains += plan.drain_due(t) ? 1u : 0u;
        assert(drains == 3 && "the drain cadence moved with the health tick");
    }

    // ---- counts are taken only once enabled, and the flag is atomic --------
    // The init thread enables health while CUPTI's callback threads may
    // already be reading the switch: the reader must see it, and nothing it
    // counted before seeing it may have been kept.
    {
        perfagent::HealthCounts h;
        h.count_exec(false);
        assert(h.execs() == 0 && "counted before enable");
        std::atomic<bool> saw{false};
        std::thread reader([&h, &saw] {
            for (long spins = 0; spins < 2000000000L && !h.on(); spins++) {
            }
            saw = h.on();
            for (int i = 0; i < 1000; i++) h.count_exec(i % 4 == 0);
        });
        std::this_thread::sleep_for(std::chrono::milliseconds(20));
        h.enable();
        reader.join();
        assert(saw && "the reader never saw health enabled");
        assert(h.execs() == 1000 && h.zero_time() == 250);
    }

    printf("health_test: ok\n");
    return 0;
}
