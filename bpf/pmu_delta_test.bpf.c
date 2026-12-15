//go:build ignore
// Test harness for pmu_delta.h: runs the production pmu_advance on values
// the test supplies, so its rules are checked in the kernel's own C.
#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include "pmu_delta.h"

struct pmu_step {
    s64 err[PMU_NR_EVENTS];
    u64 cur[PMU_NR_EVENTS];
};

struct pmu_result {
    u64 out[PMU_NR_EVENTS];
    u32 measured;
    u32 _pad;
};

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __type(key, u32);
    __type(value, struct pmu_cpu_state);
    __uint(max_entries, 1);
} test_state SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __type(key, u32);
    __type(value, struct pmu_result);
    __uint(max_entries, 1);
} test_result SEC(".maps");

SEC("syscall")
int pmu_advance_step(struct pmu_step *ctx)
{
    u32 key = 0;
    struct pmu_cpu_state *st = bpf_map_lookup_elem(&test_state, &key);
    struct pmu_result *res = bpf_map_lookup_elem(&test_result, &key);
    if (!st || !res)
        return 1;

    long err[PMU_NR_EVENTS];
    u64 cur[PMU_NR_EVENTS];
    u64 out[PMU_NR_EVENTS];
    for (int i = 0; i < PMU_NR_EVENTS; i++) {
        err[i] = ctx->err[i];
        cur[i] = ctx->cur[i];
    }
    res->measured = pmu_advance(st, err, cur, out);
    for (int i = 0; i < PMU_NR_EVENTS; i++)
        res->out[i] = out[i];
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
