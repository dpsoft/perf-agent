// The grant half of activation, without an agent: a hand-rolled abstract
// server stands in for gpuprobe's grant listener.
#include "activation.h"
#include "deadline.h"
#include "enroll.h"

#include <atomic>
#include <cassert>
#include <csignal>

#include <poll.h>
#include <cstdio>
#include <cstring>
#include <ctime>
#include <string>
#include <thread>

#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <unistd.h>

using perfagent::activation_mode;
using perfagent::Deadline;
using perfagent::grant_name_from_maps;
using perfagent::grant_request;
using perfagent::grant_result_name;
using perfagent::GrantResult;
using perfagent::kActivationAlways;
using perfagent::kActivationGrant;
using perfagent::kGrantRequest;

namespace {

std::atomic<int> g_signals{0};
void count_signal(int) { g_signals.fetch_add(1); }

long mono_ms() {
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (long)t.tv_sec * 1000L + t.tv_nsec / 1000000L;
}

int bind_abstract(const char *name) {
    const int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    assert(fd >= 0);
    struct sockaddr_un sa;
    memset(&sa, 0, sizeof(sa));
    sa.sun_family = AF_UNIX;
    const size_t nlen = strlen(name);
    memcpy(sa.sun_path + 1, name, nlen);
    const socklen_t salen =
        (socklen_t)(offsetof(struct sockaddr_un, sun_path) + 1 + nlen);
    assert(bind(fd, (struct sockaddr *)&sa, salen) == 0);
    assert(listen(fd, 8) == 0);
    return fd;
}

// What one accepted connection did, as seen by the server.
struct Seen {
    std::atomic<int> accepted{0};
    std::atomic<bool> request_ok{false};
};

// Accepts one connection, reads the request, then answers `reply`. A reply
// of 0 holds the connection open for hold_ms without answering; a reply of
// -1 closes without answering (EOF).
std::thread serve_once(int lfd, int reply, unsigned hold_ms, Seen *seen) {
    return std::thread([lfd, reply, hold_ms, seen] {
        const int cfd = accept(lfd, nullptr, nullptr);
        if (cfd < 0) return;
        seen->accepted.fetch_add(1);
        unsigned char buf[16];
        size_t got = 0;
        while (got < sizeof(kGrantRequest)) {
            const ssize_t n = read(cfd, buf + got, sizeof(buf) - got);
            if (n <= 0) break;
            got += (size_t)n;
        }
        seen->request_ok = got == sizeof(kGrantRequest) &&
                           memcmp(buf, kGrantRequest, sizeof(kGrantRequest)) == 0;
        if (reply > 0) {
            const char b = (char)reply;
            const ssize_t n = write(cfd, &b, 1);
            (void)n;
        } else if (reply == 0) {
            usleep(hold_ms * 1000u);
        }
        close(cfd);
    });
}

GrantResult ask(const char *name, int reply) {
    const int lfd = bind_abstract(name);
    Seen seen;
    std::thread t = serve_once(lfd, reply, 0, &seen);
    const GrantResult r = grant_request(name, Deadline::in(2000));
    t.join();
    close(lfd);
    assert(seen.request_ok && "the server did not read GRANT1, version, intent");
    return r;
}

std::string temp_maps(const char *body) {
    char path[] = "/tmp/perfagent_grant_mapsXXXXXX";
    const int fd = mkstemp(path);
    assert(fd >= 0);
    const ssize_t n = write(fd, body, strlen(body));
    assert(n == (ssize_t)strlen(body));
    close(fd);
    return std::string(path);
}

}  // namespace

int main() {
    // ---- mode_parse ------------------------------------------------------
    {
        bool unrec = true;
        assert(activation_mode(nullptr, &unrec) == kActivationAlways && !unrec);
        assert(activation_mode("", &unrec) == kActivationAlways && !unrec);
        assert(activation_mode("always", &unrec) == kActivationAlways && !unrec);
        assert(activation_mode("grant", &unrec) == kActivationGrant && !unrec);
        // Unrecognised reads as grant: the safe reading under a requested cap.
        assert(activation_mode("GRANT", &unrec) == kActivationGrant && unrec);
        assert(activation_mode("yes", &unrec) == kActivationGrant && unrec);
    }

    // ---- the framing -----------------------------------------------------
    assert(sizeof(kGrantRequest) == 8);
    assert(memcmp(kGrantRequest, "GRANT1", 6) == 0);
    assert(kGrantRequest[6] == 0x01 && kGrantRequest[7] == 'A');

    // ---- result names ----------------------------------------------------
    assert(std::string(grant_result_name(perfagent::kGrantGranted)) == "granted");
    assert(std::string(grant_result_name(perfagent::kGrantDenied)) == "denied");
    assert(std::string(grant_result_name(perfagent::kGrantNoListener)) == "no-listener");
    assert(std::string(grant_result_name(perfagent::kGrantTimeout)) == "timeout");
    assert(std::string(grant_result_name(perfagent::kGrantError)) == "error");

    // ---- grant_on_G and deny_outcomes ------------------------------------
    assert(ask("perfagent-gpu-grant.test.g", 'G') == perfagent::kGrantGranted);
    assert(ask("perfagent-gpu-grant.test.d", 'D') == perfagent::kGrantDenied);
    // Any byte but 'G' is dormant; an unknown byte is a denial, not an error.
    assert(ask("perfagent-gpu-grant.test.z", 'Z') == perfagent::kGrantDenied);
    // EOF without a reply is malformed-request handling on the agent side.
    assert(ask("perfagent-gpu-grant.test.eof", -1) == perfagent::kGrantError);

    // ---- no_listener -----------------------------------------------------
    {
        const long t0 = mono_ms();
        assert(grant_request("perfagent-gpu-grant.test.nobody", Deadline::in(2000)) ==
               perfagent::kGrantNoListener);
        assert(mono_ms() - t0 < 50);
    }

    // ---- timeout_is_shared: grant then enroll fit in ONE deadline ---------
    {
        const char *g = "perfagent-gpu-grant.test.silent";
        const char *e = "perfagent-gpu-enroll.test.silent-after-grant";
        const int glfd = bind_abstract(g);
        const int elfd = bind_abstract(e);
        Seen gs, es;
        std::thread gt = serve_once(glfd, 0, 1500, &gs);
        // The enroll server speaks second-hand: it never reads, never answers.
        std::thread et([elfd, &es] {
            const int cfd = accept(elfd, nullptr, nullptr);
            if (cfd < 0) return;
            es.accepted.fetch_add(1);
            usleep(1500 * 1000u);
            close(cfd);
        });
        const long t0 = mono_ms();
        const Deadline dl = Deadline::in(300);
        assert(grant_request(g, dl) == perfagent::kGrantTimeout);
        assert(perfagent::enroll_connect_until(e, dl) == perfagent::kEnrollTimedOut);
        const long elapsed = mono_ms() - t0;
        assert(elapsed <= 350 && "grant and enroll together outlived one deadline");
        gt.join();
        // The enroll connect may or may not have been accepted before the
        // budget ran out; either way the server thread must be released.
        shutdown(elfd, SHUT_RDWR);
        close(elfd);
        et.join();
        close(glfd);
    }

    // ---- grant_zero_budget_is_dormant ------------------------------------
    {
        const char *n = "perfagent-gpu-grant.test.zero";
        const int lfd = bind_abstract(n);
        assert(grant_request(n, Deadline::in(0)) == perfagent::kGrantTimeout);
        // Nothing connected: a zero budget never reaches the agent.
        struct pollfd pfd = {lfd, POLLIN, 0};
        assert(poll(&pfd, 1, 0) == 0 && "a zero budget still connected");
        close(lfd);
    }

    // ---- signals_do_not_extend -------------------------------------------
    {
        const char *n = "perfagent-gpu-grant.test.signals";
        const int lfd = bind_abstract(n);
        Seen seen;
        std::thread t = serve_once(lfd, 0, 3000, &seen);

        struct sigaction sa;
        memset(&sa, 0, sizeof(sa));
        sa.sa_handler = count_signal;
        sigemptyset(&sa.sa_mask);
        sa.sa_flags = 0;  // no SA_RESTART: the read must see EINTR
        struct sigaction old_sa;
        assert(sigaction(SIGALRM, &sa, &old_sa) == 0);
        struct itimerval it;
        memset(&it, 0, sizeof(it));
        it.it_interval.tv_usec = 50000;
        it.it_value.tv_usec = 50000;
        assert(setitimer(ITIMER_REAL, &it, nullptr) == 0);

        const long t0 = mono_ms();
        const GrantResult r = grant_request(n, Deadline::in(300));
        const long elapsed = mono_ms() - t0;

        memset(&it, 0, sizeof(it));
        setitimer(ITIMER_REAL, &it, nullptr);
        sigaction(SIGALRM, &old_sa, nullptr);

        assert(g_signals.load() >= 2 && "the timer never fired; the test proves nothing");
        assert(r == perfagent::kGrantTimeout);
        assert(elapsed <= 350 && "a signal storm extended the grant wait");
        t.join();
        close(lfd);
    }

    // ---- grant_name_from_maps --------------------------------------------
    {
        const std::string p = temp_maps(
            "55e0d0a00000-55e0d0a01000 r--p 00000000 fd:01 100 /bin/thing\n"
            "7fc9a0a00000-7fc9a0a21000 r-xp 00001000 08:02 4242 /lib/libshim.so\n");
        char gname[128], ename[128];
        assert(grant_name_from_maps(p.c_str(), 0x7fc9a0a10000UL, gname, sizeof(gname)));
        assert(std::string(gname) == "perfagent-gpu-grant.v1.8.2.4242");
        assert(perfagent::enroll_name_from_maps(p.c_str(), 0x7fc9a0a10000UL, ename,
                                                sizeof(ename)));
        assert(std::string(ename).substr(std::string("perfagent-gpu-enroll.v1.").size()) ==
               std::string(gname).substr(std::string("perfagent-gpu-grant.v1.").size()));
        assert(!grant_name_from_maps("/nonexistent/maps", 0x10UL, gname, sizeof(gname)));
        unlink(p.c_str());
    }

    printf("activation_test: ok\n");
    return 0;
}
