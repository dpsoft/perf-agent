// A gunicorn-like master that forks N CUDA workers BEFORE cuInit (as
// gunicorn without --preload does), for the --gpu-max-workers manual test. Each worker runs kernels for `secs`
// seconds, checking every CUDA error and the computed result, prints a
// summary and exits normally (so atexit handlers run). With hold=1 a worker
// pauses after the work until SIGTERM, which also exits normally.
#include <cuda_runtime.h>
#include <atomic>
#include <cmath>
#include <csignal>
#include <cstdio>
#include <cstdlib>
#include <ctime>
#include <sys/wait.h>
#include <unistd.h>

__global__ void work(float *y, int n) {
    int i = blockIdx.x * blockDim.x + threadIdx.x;
    if (i < n) y[i] = y[i] * 0.5f + 1.0f;   // converges to 2.0
}

static volatile sig_atomic_t g_stop = 0;
static void on_term(int) { g_stop = 1; }

#define CK(x) do { cudaError_t e = (x); if (e != cudaSuccess) { \
    fprintf(stderr, "worker %d: %s: %s\n", getpid(), #x, cudaGetErrorString(e)); return 2; } } while (0)

static int worker(int slot, int secs, int hold, int launches, int sleep_us) {
    signal(SIGTERM, on_term);
    const int n = 1 << 16;
    float *y;
    CK(cudaMalloc(&y, n * sizeof(float)));
    CK(cudaMemset(y, 0, n * sizeof(float)));
    long iters = 0;
    time_t end = time(nullptr) + secs;
    while (!g_stop && time(nullptr) < end) {
        for (int k = 0; k < launches; k++) work<<<(n + 255) / 256, 256>>>(y, n);
        CK(cudaGetLastError());
        CK(cudaDeviceSynchronize());
        iters++;
        if (sleep_us) usleep(sleep_us);
    }
    float h[4];
    CK(cudaMemcpy(h, y, sizeof(h), cudaMemcpyDeviceToHost));
    int ok = iters == 0 || std::fabs(h[0] - 2.0f) < 1e-3f;
    printf("ready %d iters=%ld result=%s slot=%d\n", getpid(), iters, ok ? "ok" : "BAD", slot);
    fflush(stdout);
    while (hold && !g_stop) pause();
    return ok ? 0 : 3;
}

int main(int argc, char **argv) {
    int n = argc > 1 ? atoi(argv[1]) : 2;
    int secs = argc > 2 ? atoi(argv[2]) : 5;
    int hold = argc > 3 ? atoi(argv[3]) : 1;
    int launches = argc > 4 ? atoi(argv[4]) : 20;
    int sleep_us = argc > 5 ? atoi(argv[5]) : 5000;
    // Like gunicorn's max_requests: a worker that exits normally is replaced
    // by a fresh fork while the run is younger than respawn_secs.
    int respawn_secs = argc > 6 ? atoi(argv[6]) : 0;
    time_t t_end = time(nullptr) + respawn_secs;
    pid_t *kids = (pid_t *)calloc(n, sizeof(pid_t));
    for (int i = 0; i < n; i++) {
        pid_t p = fork();
        if (p < 0) { perror("fork"); return 1; }
        if (p == 0) return worker(i, secs, hold, launches, sleep_us);
        kids[i] = p;
    }
    struct sigaction sa{};
    sa.sa_handler = on_term;   // no SA_RESTART: wait() must return EINTR
    sigaction(SIGTERM, &sa, nullptr);
    int bad = 0, left = n, forwarded = 0;
    while (left > 0) {
        int st;
        pid_t w = wait(&st);
        if (w < 0) {
            // Only children not yet reaped: a reaped PID may already belong
            // to an unrelated process.
            if (g_stop && !forwarded) {
                for (int i = 0; i < n; i++)
                    if (kids[i] > 0) kill(kids[i], SIGTERM);
                forwarded = 1;
            }
            continue;
        }
        left--;
        if (!WIFEXITED(st) || WEXITSTATUS(st)) bad++;
        int slot = -1;
        for (int i = 0; i < n; i++)
            if (kids[i] == w) slot = i;
        if (slot >= 0) kids[slot] = 0;   // reaped: no longer ours to signal
        if (slot >= 0 && !g_stop && respawn_secs && time(nullptr) < t_end) {
            pid_t p = fork();
            if (p == 0) return worker(slot, secs, hold, launches, sleep_us);
            if (p > 0) {
                kids[slot] = p;
                left++;
                printf("respawn %d -> %d\n", w, p); fflush(stdout);
            }
        }
    }
    printf("master: %d worker(s) failed\n", bad);
    return bad ? 1 : 0;
}
