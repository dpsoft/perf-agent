//go:build ignore
// Test harness for pmu_delta.h: runs the production helpers on values the
// test supplies, so their rules are checked in the kernel's own C.
#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include "pmu_delta.h"

struct pmu_step {
    u32 mask;
    u32 _pad;
    s64 err[PMU_NR_EVENTS];
    struct pmu_read cur[PMU_NR_EVENTS];
};

struct pmu_result {
    struct pmu_delta out[PMU_NR_EVENTS];
    u32 measured;
    u32 _pad;
};

struct acc_step {
    u32 mask;
    u32 _pad;
    struct pmu_delta d[PMU_NR_EVENTS];
};

struct mul_div_step {
    u64 a, b, c;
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

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __type(key, u32);
    __type(value, u64);
    __uint(max_entries, 1);
} test_mul_div SEC(".maps");

SEC("syscall")
int pmu_advance_step(struct pmu_step *ctx)
{
    u32 key = 0;
    struct pmu_cpu_state *st = bpf_map_lookup_elem(&test_state, &key);
    struct pmu_result *res = bpf_map_lookup_elem(&test_result, &key);
    if (!st || !res)
        return 1;

    long err[PMU_NR_EVENTS];
    struct pmu_read cur[PMU_NR_EVENTS];
    struct pmu_delta out[PMU_NR_EVENTS];
    for (int i = 0; i < PMU_NR_EVENTS; i++) {
        err[i] = ctx->err[i];
        cur[i] = ctx->cur[i];
    }
    res->measured = pmu_advance(st, ctx->mask, err, cur, out);
    for (int i = 0; i < PMU_NR_EVENTS; i++)
        res->out[i] = out[i];
    return 0;
}

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __type(key, u32);
    __type(value, struct pmu_acc);
    __uint(max_entries, 1);
} test_acc SEC(".maps");

SEC("syscall")
int pmu_accumulate_step(struct acc_step *ctx)
{
    u32 key = 0;
    struct pmu_acc *acc = bpf_map_lookup_elem(&test_acc, &key);
    if (!acc)
        return 1;
    struct pmu_delta d[PMU_NR_EVENTS];
    for (int i = 0; i < PMU_NR_EVENTS; i++)
        d[i] = ctx->d[i];
    pmu_accumulate(acc, ctx->mask, d);
    return 0;
}

SEC("syscall")
int pmu_mul_div_step(struct mul_div_step *ctx)
{
    u32 key = 0;
    u64 *res = bpf_map_lookup_elem(&test_mul_div, &key);
    if (!res)
        return 1;
    *res = pmu_mul_div(ctx->a, ctx->b, ctx->c);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";
