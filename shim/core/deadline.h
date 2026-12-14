// One absolute deadline for a whole socket exchange, shared by the grant
// request and the enroll rendezvous.
//
// The budget is a CLOCK_MONOTONIC deadline, not a per-syscall timeout. Two
// bugs live in the obvious alternative, and both were measured:
//
//   1. A per-call SO_RCVTIMEO is re-armed from zero on every retry. EINTR is
//      not exotic in a profiled process - a Go runtime's SIGURG, a JVM, a
//      setitimer, a second profiler - and a signal arriving faster than the
//      budget makes the wait NEVER expire. With a 500ms budget and SIGALRM
//      every 100ms, a producer sat blocked past 25s with no upper bound.
//   2. SO_SNDTIMEO on the connect plus SO_RCVTIMEO on the read is TWO
//      budgets, so the real worst case was 2x what was documented.
//
// So: read the clock once, and before every blocking call set the socket
// timeout to what is left of it. Zero or less means give up now - never
// "wait forever", which is what a zero struct timeval means to the kernel.
//
// In grant mode the grant wait and the enroll wait share one Deadline, so
// the time the application can be held in its own initialisation is the one
// configured budget, split between the two, never their sum.
#ifndef PERFAGENT_DEADLINE_H
#define PERFAGENT_DEADLINE_H

#include <ctime>

#include <sys/socket.h>
#include <sys/time.h>

namespace perfagent {

struct Deadline {
    long ms;  // CLOCK_MONOTONIC milliseconds

    static long now_ms() {
        struct timespec t;
        clock_gettime(CLOCK_MONOTONIC, &t);
        return (long)t.tv_sec * 1000L + t.tv_nsec / 1000000L;
    }
    static Deadline in(unsigned budget_ms) {
        return Deadline{now_ms() + (long)budget_ms};
    }
    // Remaining budget, floored at zero.
    long left() const {
        const long d = ms - now_ms();
        return d > 0 ? d : 0;
    }
};

// Arms both socket timeouts at the remaining budget. Returns false when the
// budget is spent, which the caller must treat as a timeout rather than as a
// blocking call.
inline bool arm_socket(int fd, const Deadline &dl) {
    const long left = dl.left();
    if (left <= 0) return false;
    struct timeval tv;
    tv.tv_sec = (time_t)(left / 1000);
    tv.tv_usec = (suseconds_t)((left % 1000) * 1000);
    if (setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv)) != 0) return false;
    return setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv)) == 0;
}

}  // namespace perfagent

#endif
