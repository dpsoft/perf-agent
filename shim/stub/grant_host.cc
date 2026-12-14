// Grant-mode dormancy, checked on the real CUPTI adapter without a GPU.
//
// dlopens libperfagent-gpu-nvidia.so the way the CUDA driver does, calls
// InitializeInjection, and then reads /proc/self/maps: a worker the agent did
// not grant must return before CUPTI is loaded, so libcupti must not be
// mapped. The agent side is played by a forked child bound to the adapter's
// own grant address (derived, like the adapter does, from the .so's device and
// inode).
//
//   grant_host <adapter.so> --serve=none|D|silent --expect=<grant result|n/a>
//
// The adapter's log goes to a temporary file (PERFAGENT_GPU_LOG) and the host
// checks it for "activation=<mode> grant=<expect>". Exit 0 means every check
// held; anything else prints what did not.
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>

#include <dlfcn.h>
#include <signal.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <unistd.h>

namespace {

int fail(const char *what) {
    fprintf(stderr, "grant-host: FAIL: %s\n", what);
    return 1;
}

std::string read_file(const char *path) {
    std::string out;
    FILE *f = fopen(path, "re");
    if (!f) return out;
    char buf[4096];
    size_t n;
    while ((n = fread(buf, 1, sizeof(buf), f)) > 0) out.append(buf, n);
    fclose(f);
    return out;
}

// The grant address for the mapped `so`, read from /proc/self/maps the way the
// adapter reads its own: stat(2) and maps disagree on the device of a btrfs
// file, and only the maps spelling is what the adapter connects to.
bool grant_name_for(const char *so, char *name, size_t namesz) {
    char real[4096];
    if (!realpath(so, real)) return false;
    FILE *f = fopen("/proc/self/maps", "re");
    if (!f) return false;
    char line[4096];
    bool ok = false;
    while (fgets(line, sizeof(line), f)) {
        unsigned long lo, hi, off, ino;
        unsigned maj, min;
        char perms[8], path[4096] = {0};
        if (sscanf(line, "%lx-%lx %7s %lx %x:%x %lu %4095s", &lo, &hi, perms, &off, &maj, &min,
                   &ino, path) != 8)
            continue;
        if (strcmp(path, real) != 0) continue;
        snprintf(name, namesz, "perfagent-gpu-grant.v1.%u.%u.%lu", maj, min, ino);
        ok = true;
        break;
    }
    fclose(f);
    return ok;
}

// Binds `name` and serves one request with `mode` ('D' answers D, 's' holds
// silent), in a child. Returns the child's pid once it is listening.
pid_t start_server(const char *name, char mode) {
    int ready[2];
    if (pipe(ready) != 0) return -1;
    const pid_t pid = fork();
    if (pid != 0) {
        close(ready[1]);
        char b;
        const ssize_t n = read(ready[0], &b, 1);
        close(ready[0]);
        return n == 1 ? pid : -1;
    }
    close(ready[0]);
    const int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    struct sockaddr_un sa;
    memset(&sa, 0, sizeof(sa));
    sa.sun_family = AF_UNIX;
    memcpy(sa.sun_path + 1, name, strlen(name));
    const socklen_t salen =
        (socklen_t)(offsetof(struct sockaddr_un, sun_path) + 1 + strlen(name));
    if (bind(fd, (struct sockaddr *)&sa, salen) != 0 || listen(fd, 4) != 0) _exit(2);
    const char ok = 1;
    if (write(ready[1], &ok, 1) != 1) _exit(2);
    const int c = accept(fd, nullptr, nullptr);
    if (c < 0) _exit(2);
    char req[8];
    size_t got = 0;
    while (got < sizeof(req)) {
        const ssize_t n = read(c, req + got, sizeof(req) - got);
        if (n <= 0) break;
        got += (size_t)n;
    }
    if (mode == 'D') {
        const char d = 'D';
        if (write(c, &d, 1) != 1) _exit(2);
    } else {
        sleep(5);
    }
    _exit(0);
}

}  // namespace

int main(int argc, char **argv) {
    if (argc != 4) {
        fprintf(stderr, "usage: grant_host <adapter.so> --serve=none|D|silent --expect=<r>\n");
        return 2;
    }
    const char *so = argv[1];
    const char *serve = argv[2] + strlen("--serve=");
    const char *expect = argv[3] + strlen("--expect=");

    char logpath[] = "/tmp/perfagent_grant_logXXXXXX";
    const int lfd = mkstemp(logpath);
    if (lfd < 0) return fail("mkstemp");
    close(lfd);
    setenv("PERFAGENT_GPU_LOG", logpath, 1);

    // dlopen first: it maps the adapter but runs nothing of it, and the
    // mapping is what names the grant address.
    void *h = dlopen(so, RTLD_NOW | RTLD_LOCAL);
    if (!h) {
        fprintf(stderr, "grant-host: dlopen %s: %s\n", so, dlerror());
        return 1;
    }
    char name[128];
    if (!grant_name_for(so, name, sizeof(name))) return fail("adapter mapping not found");

    pid_t server = -1;
    if (!strcmp(serve, "D")) server = start_server(name, 'D');
    if (!strcmp(serve, "silent")) server = start_server(name, 's');
    if (strcmp(serve, "none") != 0 && server < 0) return fail("server did not start");
    using init_fn = int (*)(void);
    auto init = (init_fn)dlsym(h, "InitializeInjection");
    if (!init) return fail("no InitializeInjection");

    const int rc = init();

    const std::string maps = read_file("/proc/self/maps");
    const bool cupti = maps.find("libcupti") != std::string::npos;
    const std::string log = read_file(logpath);
    unlink(logpath);
    if (server > 0) {
        kill(server, SIGKILL);
        waitpid(server, nullptr, 0);
    }

    const bool grant_mode = strcmp(expect, "n/a") != 0;
    const std::string want = std::string("activation=") + (grant_mode ? "grant" : "always") +
                             " grant=" + expect;
    printf("rc=%d libcupti_mapped=%d log_has=%d\n", rc, cupti ? 1 : 0,
           log.find(want) != std::string::npos ? 1 : 0);

    if (rc != 1) return fail("InitializeInjection did not return 1");
    if (log.find(want) == std::string::npos) {
        fprintf(stderr, "grant-host: log was:\n%s", log.c_str());
        return fail(("log has no '" + want + "'").c_str());
    }
    if (grant_mode && cupti) return fail("libcupti is mapped in a dormant worker");
    return 0;
}
