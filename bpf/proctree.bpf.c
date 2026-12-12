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
#include "eexist.h"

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
    EV_REPLACED = 5,
};

enum {
    STAT_FORK_ADDED,
    STAT_OVERFLOW_ATTEMPTS,
    STAT_EEXIST_SAME,
    STAT_INVARIANT_REPLACED,
    STAT_EXEC_BUMPED,
    STAT_EXIT_DELETED,
    STAT_BOOT_INSERTED,
    STAT_BOOT_RECHECK_DELETED,
    STAT_RING_LOST,
    STAT_EEXIST_VANISHED,
    STAT_EEXIST_KEPT_NEWER,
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

// What insert_followed did. ADDED and REPLACED wrote the entry, so a caller
// that cannot rule out a concurrent exit owns the live recheck.
enum {
    INS_ADDED = 0,
    INS_NONE = 1,
    INS_REPLACED = 2,
};

// insert_followed is the one path that writes a membership entry. A TGID
// already present goes through eexist_decide: a vanished entry is retried
// with BPF_NOEXIST rather than blindly re-inserted, and an older lifetime
// never replaces a newer one. Returns INS_* or a negative errno.
static __always_inline long insert_followed(struct task_struct *task, __u32 tgid,
                                            struct followed_val *v)
{
    long err = bpf_map_update_elem(&followed, &tgid, v, BPF_NOEXIST);
    if (err != -PT_EEXIST)
        return err; // INS_ADDED (0), or the overflow errno

    struct followed_val *cur = bpf_map_lookup_elem(&followed, &tgid);
    __u64 stored = cur ? cur->start_ns : 0;
    switch (eexist_decide(cur != NULL, stored, v->start_ns)) {
    case EEXIST_SAME:
        stat(STAT_EEXIST_SAME);
        return INS_NONE;
    case EEXIST_KEEP_NEWER:
        stat(STAT_EEXIST_KEPT_NEWER);
        return INS_NONE;
    case EEXIST_REPLACE:
        if (bpf_map_update_elem(&followed, &tgid, v, BPF_ANY))
            return INS_NONE;
        stat(STAT_INVARIANT_REPLACED);
        emit(EV_REPLACED, task, v->start_ns, v->creator_tgid, v->exec_rev);
        return INS_REPLACED;
    default: // EEXIST_VANISHED
        stat(STAT_EEXIST_VANISHED);
        err = bpf_map_update_elem(&followed, &tgid, v, BPF_NOEXIST);
        if (err == -PT_EEXIST)
            return INS_NONE; // another writer won; its own path decides
        return err;
    }
}

SEC("tp_btf/sched_process_fork")
int BPF_PROG(handle_fork, struct task_struct *parent, struct task_struct *child)
{
    __u32 pid = BPF_CORE_READ(child, pid);
    __u32 tgid = BPF_CORE_READ(child, tgid);
    if (pid != tgid)
        return 0; // CLONE_THREAD: a thread, not a new process

    // Creator lineage: whoever called fork/clone, which differs from
    // real_parent only under CLONE_PARENT.
    __u32 creator = bpf_get_current_pid_tgid() >> 32;
    if (!followed_has(creator))
        return 0;

    struct followed_val v = {
        .start_ns = BPF_CORE_READ(child, start_boottime),
        .creator_tgid = creator,
    };
    // The tracepoint fires before wake_up_new_task, so the child cannot have
    // exited yet and no live recheck is needed here.
    long err = insert_followed(child, tgid, &v);
    if (err == -PT_E2BIG || err == -PT_ENOMEM) {
        overflow(child, creator);
        return 0;
    }
    if (err == INS_ADDED) {
        stat(STAT_FORK_ADDED);
        emit(EV_FORK, child, v.start_ns, creator, 0);
    }
    return 0;
}

SEC("tp_btf/sched_process_exec")
int BPF_PROG(handle_exec, struct task_struct *p)
{
    __u32 tgid = BPF_CORE_READ(p, tgid);
    struct followed_val *cur = bpf_map_lookup_elem(&followed, &tgid);
    if (!cur || cur->start_ns != BPF_CORE_READ(p, group_leader, start_boottime))
        return 0;
    // The XADD result cannot be used at the default -mcpu, so the revision is
    // read back. Two execs of one thread group cannot interleave here
    // (exec holds cred_guard_mutex and de_thread leaves one thread), so the
    // read sees this exec's increment.
    __sync_fetch_and_add(&cur->exec_rev, 1);
    __u32 rev = cur->exec_rev;
    stat(STAT_EXEC_BUMPED);
    emit(EV_EXEC, p, cur->start_ns, cur->creator_tgid, rev);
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
    __u32 tgid = BPF_CORE_READ(p, tgid);
    struct followed_val *cur = bpf_map_lookup_elem(&followed, &tgid);
    if (!cur)
        return 0;
    __u64 start_ns = BPF_CORE_READ(p, group_leader, start_boottime);
    if (cur->start_ns != start_ns)
        return 0;
    __u32 creator = cur->creator_tgid;
    __u32 rev = cur->exec_rev;
    // Every thread exiting after the last decrement reads live == 0, so
    // several can get here; only the one whose delete succeeds reports.
    if (bpf_map_delete_elem(&followed, &tgid))
        return 0;
    stat(STAT_EXIT_DELETED);
    emit(EV_EXIT, p, start_ns, creator, rev);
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

    struct followed_val g = {
        .start_ns = BPF_CORE_READ(task, start_boottime),
    };
    if (tgid == root_tgid) {
        // The root rule fires in the first pass only. A later occupant of
        // the root's number is never adopted by it.
        if (rg->state != ROOT_UNSEEDED)
            return 0;
    } else {
        __u32 parent = BPF_CORE_READ(task, real_parent, tgid);
        if (!followed_has(parent))
            return 0;
        g.creator_tgid = parent;
    }

    long err = insert_followed(task, tgid, &g);
    if (err == -PT_E2BIG || err == -PT_ENOMEM) {
        overflow(task, g.creator_tgid);
        return 0;
    }
    if (err != INS_ADDED && err != INS_REPLACED)
        return 0;
    if (err == INS_ADDED)
        stat(STAT_BOOT_INSERTED);

    // do_exit decrements live before sched_process_exit runs: either this
    // read sees 0, or handle_exit runs after our insert and deletes the
    // entry. Both orders leave no stale entry.
    if (BPF_CORE_READ(task, signal, live.counter) == 0) {
        struct followed_val *cur = bpf_map_lookup_elem(&followed, &tgid);
        if (cur && cur->start_ns == g.start_ns) {
            if (bpf_map_delete_elem(&followed, &tgid) == 0)
                stat(STAT_BOOT_RECHECK_DELETED);
        }
        return 0;
    }
    if (tgid == root_tgid) {
        rg->start_ns = g.start_ns;
        rg->tgid = root_tgid;
        rg->state = ROOT_SEEDED;
    }
    return 0;
}
