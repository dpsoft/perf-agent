// When a granted worker's health snapshot goes out: on first delivery, on
// change, and every kHealthRefreshMs regardless, only while the receiver is
// enabled.
#include "health.h"

#include <cassert>
#include <cstdio>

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

    printf("health_test: ok\n");
    return 0;
}
