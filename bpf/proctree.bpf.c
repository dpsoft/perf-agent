//go:build ignore
//
// proctree.bpf.c - keeps the follow-children set (the `followed` map) current
// from the kernel, synchronously with the lifecycle it describes.
//
//   handle_fork   inserts a new thread group before it first runs, when the
//                 process that created it is followed;
//   handle_exec   bumps the lifetime's exec revision in place;
//   handle_exit   deletes the entry when the whole thread group is dead;
//   bootstrap_task (iter/task) adds the processes already alive at attach:
//                 the root once, then leaders whose parent is followed.
//
// Userspace never writes `followed`. Every entry carries the exact
// start_boottime in nanoseconds, which /proc cannot reproduce (it reports
// clock ticks), so a membership is a generation (tgid, start_ns) and a
// recycled PID is admitted only if a followed process creates it.

#if defined(__TARGET_ARCH_arm64)
#include "vmlinux_arm64.h"
#else
#include "vmlinux.h"
#endif
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>
#include <bpf/bpf_core_read.h>

#include "followed.h"

char LICENSE[] SEC("license") = "GPL";

// vmlinux.h carries no errno values; these are ABI-stable on every arch.
#define PT_E2BIG 7
#define PT_ENOMEM 12
#define PT_EEXIST 17

enum {
    EV_FORK = 1,
    EV_EXEC = 2,
    EV_EXIT = 3,
    EV_OVERFLOW = 4,
};

enum {
    STAT_FORK_ADDED,
    STAT_OVERFLOW_ATTEMPTS,
    STAT_EEXIST_SAME,
    STAT_EXEC_BUMPED,
    STAT_EXIT_DELETED,
    STAT_BOOT_INSERTED,
    STAT_BOOT_RECHECK_DELETED,
    STAT_RING_LOST,
    STAT_MAX,
};

enum {
    ROOT_UNSEEDED = 0,
    ROOT_SEEDED = 1,
};

struct proctree_event {
    __u32 kind;
    __u32 tgid;
    __u64 start_ns;
    __u32 creator_tgid;
    __u32 exec_rev;
    char comm[16];
};

struct root_gen_val {
    __u64 start_ns;
    __u32 tgid;
    __u32 state;
};

struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, 256 * 1024);
} proctree_events SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, STAT_MAX);
    __type(key, __u32);
    __type(value, __u64);
} proctree_stats SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, struct root_gen_val);
} root_gen SEC(".maps");

// The TGID whose subtree is followed. Set by userspace before load.
const volatile __u32 root_tgid = 0;

// Force BTF emission for the types userspace decodes.
const struct proctree_event *unused_proctree_event __attribute__((unused));
const struct root_gen_val *unused_root_gen_val __attribute__((unused));
const struct followed_val *unused_followed_val __attribute__((unused));
const struct followed_key *unused_followed_key __attribute__((unused));

static __always_inline void stat(__u32 idx)
{
    __u64 *v = bpf_map_lookup_elem(&proctree_stats, &idx);
    if (v)
        (*v)++;
}

static __always_inline void emit(__u32 kind, struct task_struct *task, __u64 start_ns,
                                 __u32 creator, __u32 exec_rev)
{
    struct proctree_event *e = bpf_ringbuf_reserve(&proctree_events, sizeof(*e), 0);
    if (!e) {
        stat(STAT_RING_LOST);
        return;
    }
    e->kind = kind;
    e->tgid = BPF_CORE_READ(task, tgid);
    e->start_ns = start_ns;
    e->creator_tgid = creator;
    e->exec_rev = exec_rev;
    BPF_CORE_READ_STR_INTO(&e->comm, task, comm);
    bpf_ringbuf_submit(e, 0);
}

// overflow is shared by fork and bootstrap: a process that could not be
// inserted is not followed, and neither are its later descendants. Userspace
// deduplicates the events per lifetime.
static __always_inline void overflow(struct task_struct *task, __u32 creator)
{
    stat(STAT_OVERFLOW_ATTEMPTS);
    emit(EV_OVERFLOW, task, BPF_CORE_READ(task, start_boottime), creator, 0);
}

// An insert that finds its exact key present is the same lifetime: bootstrap
// raced fork, or a repeated pass. It keeps the stored exec_rev and counts.
SEC("tp_btf/sched_process_fork")
int BPF_PROG(handle_fork, struct task_struct *parent, struct task_struct *child)
{
    __u32 pid = BPF_CORE_READ(child, pid);
    __u32 tgid = BPF_CORE_READ(child, tgid);
    if (pid != tgid)
        return 0; // CLONE_THREAD: a thread, not a new process

    // Creator lineage: the tracepoint's parent is current, the task that
    // called fork/clone, which differs from real_parent only under
    // CLONE_PARENT. Its exact generation must be a member.
    if (!followed_has_task(parent))
        return 0;
    __u32 creator = BPF_CORE_READ(parent, tgid);

    struct followed_key k = followed_key_of(child);
    struct followed_val v = { .creator_tgid = creator };
    // The tracepoint fires before wake_up_new_task, so the child cannot have
    // exited yet and no live recheck is needed here.
    long err = bpf_map_update_elem(&followed, &k, &v, BPF_NOEXIST);
    if (err == -PT_E2BIG || err == -PT_ENOMEM) {
        overflow(child, creator);
        return 0;
    }
    if (err == -PT_EEXIST) {
        stat(STAT_EEXIST_SAME);
        return 0;
    }
    if (err == 0) {
        stat(STAT_FORK_ADDED);
        emit(EV_FORK, child, k.start_ns, creator, 0);
    }
    return 0;
}

SEC("tp_btf/sched_process_exec")
int BPF_PROG(handle_exec, struct task_struct *p)
{
    struct followed_key k = followed_key_of(p);
    struct followed_val *cur = bpf_map_lookup_elem(&followed, &k);
    if (!cur)
        return 0;
    // The XADD result cannot be used at the default -mcpu, so the revision is
    // read back. Two execs of one thread group cannot interleave here
    // (exec holds cred_guard_mutex and de_thread leaves one thread), so the
    // read sees this exec's increment.
    __sync_fetch_and_add(&cur->exec_rev, 1);
    __u32 rev = cur->exec_rev;
    stat(STAT_EXEC_BUMPED);
    emit(EV_EXEC, p, k.start_ns, cur->creator_tgid, rev);
    return 0;
}

// Only argument 0 is read, so one program serves both the 6.6 signature
// (p) and the 7.3 one (p, group_dead).
SEC("tp_btf/sched_process_exit")
int BPF_PROG(handle_exit, struct task_struct *p)
{
    // do_exit decrements signal->live before this tracepoint fires, so the
    // last thread of the group to exit reads 0 here, whether or not it is
    // the leader.
    if (BPF_CORE_READ(p, signal, live.counter) != 0)
        return 0;
    struct followed_key k = followed_key_of(p);
    struct followed_val *cur = bpf_map_lookup_elem(&followed, &k);
    if (!cur)
        return 0;
    __u32 creator = cur->creator_tgid;
    __u32 rev = cur->exec_rev;
    // Every thread exiting after the last decrement reads live == 0, so
    // several can get here; only the one whose delete succeeds reports.
    if (bpf_map_delete_elem(&followed, &k))
        return 0;
    stat(STAT_EXIT_DELETED);
    emit(EV_EXIT, p, k.start_ns, creator, rev);
    return 0;
}

SEC("iter/task")
int bootstrap_task(struct bpf_iter__task *ctx)
{
    struct task_struct *task = ctx->task;
    if (!task)
        return 0;
    __u32 pid = BPF_CORE_READ(task, pid);
    __u32 tgid = BPF_CORE_READ(task, tgid);
    if (pid != tgid)
        return 0; // leaders only
    if (BPF_CORE_READ(task, signal, live.counter) == 0)
        return 0;

    __u32 zero = 0;
    struct root_gen_val *rg = bpf_map_lookup_elem(&root_gen, &zero);
    if (!rg)
        return 0;

    struct followed_key k = followed_key_of(task);
    struct followed_val v = {};
    if (tgid == root_tgid) {
        // The root rule fires in the first pass only. A later occupant of
        // the root's number is never adopted by it.
        if (rg->state != ROOT_UNSEEDED)
            return 0;
    } else {
        struct task_struct *parent = BPF_CORE_READ(task, real_parent);
        if (!followed_has_task(parent))
            return 0;
        v.creator_tgid = BPF_CORE_READ(parent, tgid);
    }

    long err = bpf_map_update_elem(&followed, &k, &v, BPF_NOEXIST);
    if (err == -PT_E2BIG || err == -PT_ENOMEM) {
        overflow(task, v.creator_tgid);
        return 0;
    }
    if (err == -PT_EEXIST) {
        stat(STAT_EEXIST_SAME);
        return 0;
    }
    if (err)
        return 0;
    stat(STAT_BOOT_INSERTED);

    // The iterator may hold a task that has already exited. do_exit
    // decrements live before sched_process_exit runs: either this read sees
    // 0 and the insert is undone here, or handle_exit runs after the insert
    // and deletes it. The delete names this exact generation, so a later
    // lifetime of the same TGID is a different key and cannot be touched.
    if (BPF_CORE_READ(task, signal, live.counter) == 0) {
        if (bpf_map_delete_elem(&followed, &k) == 0)
            stat(STAT_BOOT_RECHECK_DELETED);
        return 0;
    }
    if (tgid == root_tgid) {
        rg->start_ns = k.start_ns;
        rg->tgid = root_tgid;
        rg->state = ROOT_SEEDED;
    }
    return 0;
}

// gen_rec is one gen_query record: the generation of the visited task's
// thread group.
struct gen_rec {
    __u32 tgid;
    __u32 pad;
    __u64 start_ns;
};

const struct gen_rec *unused_gen_rec __attribute__((unused));

// gen_query is read-only: userspace attaches it to one process through a
// pidfd (bpf_iter_link_info.task.pid_fd) and reads which generation that
// process is, in the kernel's own nanoseconds. It visits every thread of the
// group, so each read yields one identical record per thread.
SEC("iter/task")
int gen_query(struct bpf_iter__task *ctx)
{
    struct task_struct *task = ctx->task;
    if (!task)
        return 0;
    struct gen_rec r = {
        .tgid = BPF_CORE_READ(task, tgid),
        .start_ns = BPF_CORE_READ(task, group_leader, start_boottime),
    };
    bpf_seq_write(ctx->meta->seq, &r, sizeof(r));
    return 0;
}
