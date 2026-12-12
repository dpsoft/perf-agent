// lifecycle.c - process-lifecycle workloads for the follow-children tracker.
//
//   lifecycle <mode> [n] [pre]
//
// Each role announces itself on stdout as "role=<name> pid=<n>", and the
// workload advances one phase per line read from stdin, so the test decides
// when each lifecycle step happens relative to the tracker.
#define _GNU_SOURCE
#include <dlfcn.h>
#include <pthread.h>
#include <sched.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <unistd.h>

static void role(const char *name, pid_t pid)
{
    printf("role=%s pid=%d\n", name, (int)pid);
    fflush(stdout);
}

static void step(void)
{
    char buf[64];
    if (!fgets(buf, sizeof buf, stdin))
        exit(0); // the test closed stdin: tear down
}

static void sleep_forever(void)
{
    for (;;)
        pause();
}

// --- leader-exit: the leader leaves, a thread keeps the group alive.
static void *leader_exit_thread(void *arg)
{
    (void)arg;
    step();
    pid_t c = fork();
    if (c == 0)
        sleep_forever();
    role("child", c);
    step();
    kill(c, SIGKILL);
    waitpid(c, NULL, 0);
    role("childgone", c);
    step();
    exit(0);
}

static int leader_exit(void)
{
    pthread_t t;
    role("leader", getpid());
    pthread_create(&t, NULL, leader_exit_thread, NULL);
    pthread_exit(NULL);
}

// --- thread-exec: a non-leader thread execs (de_thread).
static char *const sleep1[] = {"/bin/sleep", "1", NULL};

static void *thread_exec_thread(void *arg)
{
    (void)arg;
    step();
    execv(sleep1[0], sleep1);
    _exit(127);
}

static int thread_exec(void)
{
    pthread_t t;
    role("main", getpid());
    pthread_create(&t, NULL, thread_exec_thread, NULL);
    sleep_forever();
    return 0;
}

// --- vfork-exec.
static int vfork_exec(void)
{
    role("parent", getpid());
    step();
    pid_t c = vfork();
    if (c == 0) {
        execv(sleep1[0], sleep1);
        _exit(127);
    }
    role("child", c);
    waitpid(c, NULL, 0);
    role("childgone", c);
    step();
    return 0;
}

// --- clone-parent: the caller's CLONE_PARENT children are siblings of the
// caller. Follow the caller: the post-attach child is followed by creator
// lineage, the pre-attach one is not (real_parent is the caller's parent).
static pid_t clone_parent_child(void)
{
    pid_t c = (pid_t)syscall(SYS_clone, CLONE_PARENT | SIGCHLD, 0, 0, 0, 0);
    if (c == 0)
        sleep_forever();
    return c;
}

static int clone_parent(void)
{
    pid_t caller = fork();
    if (caller == 0) {
        role("caller", getpid());
        role("pre", clone_parent_child());
        step();
        role("post", clone_parent_child());
        step();
        exit(0);
    }
    // Reap the caller; its CLONE_PARENT children are ours to reap too.
    while (wait(NULL) > 0)
        ;
    return 0;
}

// --- double-fork: B forks C and exits, C is reparented.
static int double_fork(void)
{
    role("root", getpid());
    step();
    pid_t b = fork();
    if (b == 0) {
        pid_t c = fork();
        if (c == 0) {
            step();
            exit(0);
        }
        role("C", c);
        role("B", getpid());
        exit(0);
    }
    waitpid(b, NULL, 0);
    role("Bgone", b);
    sleep_forever();
    return 0;
}

// --- churn n: n sequential short-lived children.
static int churn(int n)
{
    role("root", getpid());
    step();
    for (int i = 0; i < n; i++) {
        pid_t c = fork();
        if (c == 0)
            _exit(0);
        waitpid(c, NULL, 0);
    }
    role("done", getpid());
    step();
    return 0;
}

// --- overflow n [pre]: n children held alive; the last also forks a
// grandchild. With "pre" they exist before the tracker attaches.
static int overflow(int n, int pre)
{
    role("root", getpid());
    if (!pre)
        step();
    for (int i = 0; i < n; i++) {
        pid_t c = fork();
        if (c == 0) {
            if (i == n - 1) {
                pid_t g = fork();
                if (g == 0)
                    sleep_forever();
                role("grandchild", g);
            }
            sleep_forever();
        }
        role(i == n - 1 ? "lastchild" : "child", c);
    }
    role("ready", getpid());
    step();
    kill(0, SIGKILL); // the whole process group, grandchild included
    return 0;
}

// --- group-exit: n children, each with 8 threads released together into
// exit_group, so several threads of one group read signal->live == 0 in the
// exit tracepoint at once.
static pthread_barrier_t gx_barrier;
static void *gx_thread(void *arg)
{
    (void)arg;
    pthread_barrier_wait(&gx_barrier);
    syscall(SYS_exit_group, 0);
    return NULL;
}

static int group_exit(int n)
{
    role("root", getpid());
    step();
    for (int i = 0; i < n; i++) {
        pid_t c = fork();
        if (c == 0) {
            enum { T = 8 };
            pthread_t th[T];
            pthread_barrier_init(&gx_barrier, NULL, T + 1);
            for (int j = 0; j < T; j++)
                pthread_create(&th[j], NULL, gx_thread, NULL);
            pthread_barrier_wait(&gx_barrier);
            syscall(SYS_exit_group, 0);
        }
        role("child", c);
    }
    for (int i = 0; i < n; i++)
        wait(NULL);
    role("allgone", getpid());
    step();
    return 0;
}

// --- exec-chain: the child execs twice (sh, then sleep).
static int exec_chain(void)
{
    role("root", getpid());
    step();
    pid_t c = fork();
    if (c == 0) {
        execl("/bin/sh", "sh", "-c", "exec /bin/sleep 1", (char *)NULL);
        _exit(127);
    }
    role("child", c);
    waitpid(c, NULL, 0);
    role("childgone", c);
    step();
    return 0;
}

// --- scan-race: workers churn (exit, and fork grandchildren that outlive
// them and are reparented) while bootstrap passes run. An orphan created and
// reparented before attach is the documented limit.
static volatile sig_atomic_t stop;
static void on_usr1(int sig) { (void)sig; stop = 1; }

static int scan_race(void)
{
    pid_t x = fork();
    if (x == 0) {
        pid_t y = fork();
        if (y == 0)
            sleep_forever();
        role("orphan", y);
        _exit(0);
    }
    waitpid(x, NULL, 0);
    role("root", getpid());
    signal(SIGUSR1, on_usr1);
    pid_t churner = fork();
    if (churner == 0) {
        signal(SIGUSR1, on_usr1);
        while (!stop) {
            pid_t w = fork();
            if (w == 0) {
                pid_t g = fork();
                if (g == 0) {
                    usleep(10000);
                    _exit(0);
                }
                _exit(0);
            }
            waitpid(w, NULL, 0);
            usleep(500);
        }
        _exit(0);
    }
    role("churner", churner);
    step();
    kill(churner, SIGUSR1);
    waitpid(churner, NULL, 0);
    usleep(100000); // let the last grandchildren finish
    role("quiet", getpid());
    step();
    return 0;
}

// --- reexec-dlopen: dlopen one library, then re-exec the same binary and
// dlopen a different one; the image and its mappings change, the TGID not.
static int reexec_dlopen(const char *self, int stage)
{
    role(stage == 0 ? "first" : "second", getpid());
    void *h = dlopen(stage == 0 ? "libm.so.6" : "libz.so.1", RTLD_NOW);
    role(h ? "loaded" : "loadfailed", getpid());
    step();
    if (stage == 0) {
        execl(self, self, "reexec-dlopen", "1", (char *)NULL);
        _exit(127);
    }
    step();
    return 0;
}

int main(int argc, char **argv)
{
    if (argc < 2) {
        fprintf(stderr, "usage: lifecycle <mode> [n] [pre]\n");
        return 2;
    }
    // Lead a process group so kill(0, ...) reaches only this tree, whoever
    // started it.
    setpgid(0, 0);
    const char *mode = argv[1];
    int n = argc > 2 ? atoi(argv[2]) : 0;
    int pre = argc > 3 && strcmp(argv[3], "pre") == 0;

    if (!strcmp(mode, "leader-exit")) return leader_exit();
    if (!strcmp(mode, "thread-exec")) return thread_exec();
    if (!strcmp(mode, "vfork-exec")) return vfork_exec();
    if (!strcmp(mode, "clone-parent")) return clone_parent();
    if (!strcmp(mode, "double-fork")) return double_fork();
    if (!strcmp(mode, "churn")) return churn(n);
    if (!strcmp(mode, "overflow")) return overflow(n, pre);
    if (!strcmp(mode, "exec-chain")) return exec_chain();
    if (!strcmp(mode, "group-exit")) return group_exit(n);
    if (!strcmp(mode, "scan-race")) return scan_race();
    if (!strcmp(mode, "reexec-dlopen")) return reexec_dlopen(argv[0], n);
    fprintf(stderr, "unknown mode %s\n", mode);
    return 2;
}
