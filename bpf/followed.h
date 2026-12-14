// followed.h - the follow-children membership map, shared by the tracker
// (proctree.bpf.c) and every profiler object that admits samples by it.
//
// Each object declares the map with the identical shape, and in follow mode
// userspace hands every profiler the tracker's map as a MapReplacement, so
// all signals consult one kernel set. cilium/ebpf requires the replaced spec
// to match exactly, which is why the definition lives in one header.
#ifndef PERFAGENT_FOLLOWED_H
#define PERFAGENT_FOLLOWED_H

#include <bpf/bpf_core_read.h>

#define FOLLOWED_MAX 1024

// One membership is one generation, and the generation is the key: the
// TGID plus the exact start_boottime of its thread-group leader, in
// nanoseconds (de_thread keeps it across a non-leader exec). Two lifetimes of
// one TGID are two keys, so a delete or update can only reach the lifetime
// it names; a hash map has no compare-and-delete to make a TGID key safe.
// pad is always zero: the key is compared bytewise.
struct followed_key {
    __u32 tgid;
    __u32 pad;
    __u64 start_ns;
};

// creator_tgid is the TGID that called fork/clone (0 for the root).
// exec_rev counts execs of this lifetime.
struct followed_val {
    __u32 creator_tgid;
    __u32 exec_rev;
};

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, FOLLOWED_MAX);
    __type(key, struct followed_key);
    __type(value, struct followed_val);
} followed SEC(".maps");

// followed_key_of names the generation task belongs to.
static __always_inline struct followed_key followed_key_of(struct task_struct *task)
{
    struct followed_key k = {
        .tgid = BPF_CORE_READ(task, tgid),
        .pad = 0,
        .start_ns = BPF_CORE_READ(task, group_leader, start_boottime),
    };
    return k;
}

// followed_has_task admits task when its exact generation is a member. A
// stale entry of an earlier lifetime of the same TGID never admits it.
static __always_inline bool followed_has_task(struct task_struct *task)
{
    struct followed_key k = followed_key_of(task);
    return bpf_map_lookup_elem(&followed, &k) != NULL;
}

#endif
