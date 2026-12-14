#include "activation.h"

#include <cerrno>
#include <cstdio>
#include <cstring>

#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

#include "enroll.h"

namespace perfagent {

const unsigned char kGrantRequest[8] = {'G', 'R', 'A', 'N', 'T', '1', 0x01, 'A'};

ActivationMode activation_mode(const char *value, bool *unrecognised) {
    if (unrecognised) *unrecognised = false;
    if (!value || !*value || strcmp(value, "always") == 0) return kActivationAlways;
    if (strcmp(value, "grant") != 0 && unrecognised) *unrecognised = true;
    return kActivationGrant;
}

const char *grant_result_name(GrantResult r) {
    switch (r) {
        case kGrantGranted:    return "granted";
        case kGrantDenied:     return "denied";
        case kGrantNoListener: return "no-listener";
        case kGrantTimeout:    return "timeout";
        case kGrantError:      return "error";
    }
    return "error";
}

bool grant_name_from_maps(const char *maps_path, unsigned long addr, char *out,
                          size_t outsz) {
    // The enroll derivation already parses maps and spells the device the
    // way the agent does; reuse it and swap the prefix, so the two names can
    // never disagree on dev:inode.
    char enroll[128];
    if (!enroll_name_from_maps(maps_path, addr, enroll, sizeof(enroll))) {
        if (out && outsz) out[0] = '\0';
        return false;
    }
    static const char kEnrollPrefix[] = "perfagent-gpu-enroll.v1.";
    if (strncmp(enroll, kEnrollPrefix, sizeof(kEnrollPrefix) - 1) != 0) return false;
    const int n = snprintf(out, outsz, "perfagent-gpu-grant.v1.%s",
                           enroll + sizeof(kEnrollPrefix) - 1);
    const bool ok = n > 0 && (size_t)n < outsz;
    if (!ok && out && outsz) out[0] = '\0';
    return ok;
}

GrantResult grant_request(const char *name, const Deadline &dl) {
    if (!name || !*name) return kGrantError;
    // A spent budget never reaches the agent: no connect, no request.
    if (dl.left() <= 0) return kGrantTimeout;

    const size_t nlen = strlen(name);
    struct sockaddr_un sa;
    memset(&sa, 0, sizeof(sa));
    sa.sun_family = AF_UNIX;
    if (nlen + 1 > sizeof(sa.sun_path)) return kGrantError;
    memcpy(sa.sun_path + 1, name, nlen);
    const socklen_t salen =
        (socklen_t)(offsetof(struct sockaddr_un, sun_path) + 1 + nlen);

    const int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return kGrantError;

    GrantResult res = kGrantError;
    bool connected = false;
    for (;;) {
        if (!arm_socket(fd, dl)) {
            res = kGrantTimeout;
            break;
        }
        if (connect(fd, (struct sockaddr *)&sa, salen) == 0 || errno == EISCONN) {
            connected = true;
            break;
        }
        if (errno == EINTR) continue;
        if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINPROGRESS) {
            res = kGrantTimeout;
            break;
        }
        res = (errno == ECONNREFUSED || errno == ENOENT) ? kGrantNoListener : kGrantError;
        break;
    }
    if (!connected) {
        close(fd);
        return res;
    }

    size_t sent = 0;
    while (sent < sizeof(kGrantRequest)) {
        if (!arm_socket(fd, dl)) {
            close(fd);
            return kGrantTimeout;
        }
        const ssize_t n = send(fd, kGrantRequest + sent, sizeof(kGrantRequest) - sent,
                               MSG_NOSIGNAL);
        if (n > 0) {
            sent += (size_t)n;
            continue;
        }
        if (n < 0 && errno == EINTR) continue;
        close(fd);
        return (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) ? kGrantTimeout
                                                                    : kGrantError;
    }

    char b = 0;
    for (;;) {
        if (!arm_socket(fd, dl)) {
            res = kGrantTimeout;
            break;
        }
        const ssize_t n = read(fd, &b, 1);
        if (n == 1) {
            res = (b == 'G') ? kGrantGranted : kGrantDenied;
            break;
        }
        if (n == 0) {
            // The agent closed without answering: it refused the request as
            // malformed or could not bind it to a followed process.
            res = kGrantError;
            break;
        }
        if (errno == EINTR) continue;
        res = (errno == EAGAIN || errno == EWOULDBLOCK) ? kGrantTimeout : kGrantError;
        break;
    }
    close(fd);
    return res;
}

GrantResult grant_with_consumer(const Deadline &dl) {
    char name[sizeof(((struct sockaddr_un *)nullptr)->sun_path)];
    const void *self = (const void *)&grant_with_consumer;
    if (!grant_name_from_maps("/proc/self/maps", (unsigned long)self, name, sizeof(name))) {
        return kGrantError;
    }
    return grant_request(name, dl);
}

}  // namespace perfagent
