// followed.h - the follow-children membership map, shared by the tracker
// (proctree.bpf.c) and every profiler object that admits samples by it.
//
// Each object declares the map with the identical shape, and in follow mode
// userspace hands every profiler the tracker's map as a MapReplacement, so
// all signals consult one kernel set. cilium/ebpf requires the replaced spec
// to match exactly, which is why the definition lives in one header.
#ifndef PERFAGENT_FOLLOWED_H
#define PERFAGENT_FOLLOWED_H

#define FOLLOWED_MAX 1024

// One membership is one generation: the TGID plus the exact start_boottime
// of its thread-group leader, in nanoseconds. creator_tgid is the TGID that
// called fork/clone (0 for the root). exec_rev counts execs of this lifetime.
struct followed_val {
    __u64 start_ns;
    __u32 creator_tgid;
    __u32 exec_rev;
};

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, FOLLOWED_MAX);
    __type(key, __u32);
    __type(value, struct followed_val);
} followed SEC(".maps");

static __always_inline bool followed_has(__u32 tgid)
{
    return bpf_map_lookup_elem(&followed, &tgid) != NULL;
}

#endif
