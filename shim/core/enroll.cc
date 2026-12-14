#include "enroll.h"
#include "deadline.h"

#include <cerrno>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>

#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <unistd.h>

namespace perfagent {

void (*enroll_after_setup_hook)(void) = nullptr;

const char *enroll_result_name(EnrollResult r) {
    switch (r) {
        case kEnrollDisabled:   return "disabled";
        case kEnrollNoAddress:  return "no-address";
        case kEnrollNoListener: return "no-listener";
        case kEnrollConfirmed:  return "confirmed";
        case kEnrollRefused:    return "refused";
        case kEnrollTimedOut:   return "timed-out";
        case kEnrollError:      return "error";
    }
    return "unknown";
}

bool enroll_name_from_maps(const char *maps_path, unsigned long addr,
                           char *out, size_t outsz) {
    if (!out || outsz == 0) return false;
    out[0] = '\0';
    FILE *f = fopen(maps_path, "re");
    if (!f) return false;
    char line[4096];
    bool ok = false;
    while (fgets(line, sizeof(line), f)) {
        unsigned long lo = 0, hi = 0, off = 0, ino = 0;
        unsigned maj = 0, min = 0;
        char perms[8] = {0};
        // 7fc9a0a00000-7fc9a0a21000 r-xp 00000000 fd:01 1234567  /path/to.so
        // The device is hex in /proc, and the consumer spells it as the
        // decimal major/minor of the same st_dev, so it is converted here
        // rather than passed through.
        if (sscanf(line, "%lx-%lx %7s %lx %x:%x %lu",
                   &lo, &hi, perms, &off, &maj, &min, &ino) != 7) {
            continue;
        }
        if (addr < lo || addr >= hi) continue;
        // An anonymous mapping has nothing the consumer's uprobe could have
        // attached to, so there is no name to agree on.
        if (ino == 0) break;
        const int n = snprintf(out, outsz, "perfagent-gpu-enroll.v1.%u.%u.%lu",
                               maj, min, ino);
        ok = n > 0 && (size_t)n < outsz;
        if (!ok) out[0] = '\0';
        break;
    }
    fclose(f);
    return ok;
}

namespace {

// The rendezvous, against either a deadline the caller already holds
// (`given`), or one taken from `timeout_ms` right after setup. The legacy
// unsigned-budget API has always started its clock there - after the address
// is built and the socket exists - so slow setup never eats the wait the
// operator configured; grant mode passes the deadline it is already spending.
//
// The budget is ONE absolute deadline for the whole rendezvous - connect and
// reply together - not a per-syscall timeout; see deadline.h.
EnrollResult connect_and_wait(const char *name, const Deadline *given, unsigned timeout_ms) {
    if (!name || !*name) return kEnrollNoAddress;
    const size_t nlen = strlen(name);
    struct sockaddr_un sa;
    memset(&sa, 0, sizeof(sa));
    sa.sun_family = AF_UNIX;
    // Abstract namespace: a leading NUL, then the name, and the address
    // length says where it ends. No filesystem entry, so nothing to clean up
    // if either end dies.
    if (nlen + 1 > sizeof(sa.sun_path)) return kEnrollNoAddress;
    memcpy(sa.sun_path + 1, name, nlen);
    const socklen_t salen =
        (socklen_t)(offsetof(struct sockaddr_un, sun_path) + 1 + nlen);

    const int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return kEnrollError;
    if (enroll_after_setup_hook) enroll_after_setup_hook();
    const Deadline dl = given ? *given : Deadline::in(timeout_ms);

    EnrollResult res = kEnrollError;
    for (;;) {
        // Re-armed from the REMAINING budget before every attempt, so a
        // stream of signals cannot extend the total wait. See `deadline`.
        if (!arm_socket(fd, dl)) {
            res = kEnrollTimedOut;
            break;
        }
        if (connect(fd, (struct sockaddr *)&sa, salen) == 0) {
            res = kEnrollConfirmed;  // provisional; the reply decides
            break;
        }
        // A connect interrupted by a signal may already have completed, and
        // the retry then reports EISCONN. That is success, not failure -
        // treating it as an error would throw away a rendezvous that had
        // actually connected, and put the producer back on the lazy path for
        // no reason.
        if (errno == EISCONN) {
            res = kEnrollConfirmed;
            break;
        }
        if (errno == EINTR) continue;
        if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINPROGRESS) {
            // The listener's backlog is full and SO_SNDTIMEO expired. The
            // consumer is alive but saturated; treat it as a timeout rather
            // than reconnecting into the same queue.
            res = kEnrollTimedOut;
            break;
        }
        // ECONNREFUSED is what an unbound abstract address gives back, and
        // it is the ordinary case: no profiler is listening for this shim.
        res = (errno == ECONNREFUSED || errno == ENOENT) ? kEnrollNoListener
                                                         : kEnrollError;
        break;
    }
    if (res != kEnrollConfirmed) {
        close(fd);
        return res;
    }

    // One status byte. The consumer writes it only after the walker's tables
    // are installed, so the read returning is the synchronisation point this
    // whole file exists for.
    char b = 0;
    for (;;) {
        if (!arm_socket(fd, dl)) {
            res = kEnrollTimedOut;
            break;
        }
        const ssize_t n = read(fd, &b, 1);
        if (n == 1) {
            res = (b == 'K') ? kEnrollConfirmed : kEnrollRefused;
            break;
        }
        if (n == 0) {
            // The consumer closed without answering: it went away mid-
            // registration. Not a timeout, and not our problem to retry.
            res = kEnrollError;
            break;
        }
        if (errno == EINTR) continue;
        res = (errno == EAGAIN || errno == EWOULDBLOCK) ? kEnrollTimedOut
                                                        : kEnrollError;
        break;
    }
    close(fd);
    return res;
}

}  // namespace

EnrollResult enroll_connect(const char *name, unsigned timeout_ms) {
    return connect_and_wait(name, nullptr, timeout_ms);
}

EnrollResult enroll_connect_until(const char *name, const Deadline &dl) {
    return connect_and_wait(name, &dl, 0);
}

unsigned enroll_timeout_ms(unsigned dflt) {
    const char *v = getenv("PERFAGENT_GPU_ENROLL_TIMEOUT_MS");
    if (!v || !*v) return dflt;
    char *end = nullptr;
    errno = 0;
    const long n = strtol(v, &end, 10);
    if (errno != 0 || end == v || *end != '\0' || n < 0 || n > 600000) return dflt;
    return (unsigned)n;
}

bool enroll_self_name(char *out, size_t outsz) {
    // The address of THIS function: enroll.cc is linked into the shim, so the
    // mapping containing it is the mapping the consumer's uprobes are on.
    const void *self = (const void *)&enroll_self_name;
    return enroll_name_from_maps("/proc/self/maps", (unsigned long)self, out, outsz);
}

namespace {

// Our own rendezvous name. Our own address, not a caller-supplied one: this
// translation unit is linked into the shim itself, so the mapping that
// contains it is the mapping the consumer's uprobes are attached to. Taking a
// caller's function address instead would risk a PLT entry in another object.
bool own_name(char *name, size_t namesz) {
    const void *self = (const void *)&enroll_with_consumer;
    return enroll_name_from_maps("/proc/self/maps", (unsigned long)self, name, namesz);
}

}  // namespace

EnrollResult enroll_with_consumer(unsigned timeout_ms) {
    if (timeout_ms == 0) return kEnrollDisabled;
    char name[sizeof(((struct sockaddr_un *)nullptr)->sun_path)];
    // Discovery first, then the budget: as it always was.
    if (!own_name(name, sizeof(name))) return kEnrollNoAddress;
    return enroll_connect(name, timeout_ms);
}

EnrollResult enroll_with_consumer_until(const Deadline &dl) {
    char name[sizeof(((struct sockaddr_un *)nullptr)->sun_path)];
    if (!own_name(name, sizeof(name))) return kEnrollNoAddress;
    return enroll_connect_until(name, dl);
}

}  // namespace perfagent
