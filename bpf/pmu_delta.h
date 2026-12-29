#ifndef PMU_DELTA_H
#define PMU_DELTA_H

// Events in one CPU's perf group, in this order: cycles (the leader),
// instructions, cache misses, branch misses.
#define PMU_NR_EVENTS 4

// pmu_read is one counter as bpf_perf_event_read_value returns it.
struct pmu_read {
    u64 counter;
    u64 enabled;
    u64 running;
};

// pmu_delta is one counter's change over a slice.
struct pmu_delta {
    u64 dc;
    u64 de;
    u64 dr;
};

// pmu_cpu_state is one CPU's counter baseline.
struct pmu_cpu_state {
    struct pmu_read prev[PMU_NR_EVENTS];
    u32 valid;
    u32 _pad;
};

struct pmu_div_ctx {
    u64 hi, lo, c, rem, q;
};

// pmu_div_step is one bit of a 128-by-64 long division, most significant
// bit first. It runs under bpf_loop so the verifier checks it once rather
// than once per iteration.
static long pmu_div_step(u64 idx, void *data)
{
    struct pmu_div_ctx *d = data;
    int i = 127 - (int)idx;
    u64 top = d->rem >> 63;
    u64 bit = i >= 64 ? (d->hi >> (i - 64)) & 1 : (d->lo >> i) & 1;

    d->rem = (d->rem << 1) | bit;
    if (top || d->rem >= d->c) {
        d->rem -= d->c;
        if (i < 64)
            d->q |= 1ULL << i;
    }
    return 0;
}

// pmu_mul_hi_div returns (r*b)/c for r < c, exactly. r*b may need 128
// bits, so the product is formed in 32-bit limbs and divided one bit at a
// time; the quotient is below b, so it fits in 64 bits.
static __always_inline u64 pmu_mul_hi_div(u64 r, u64 b, u64 c)
{
    u64 rl = r & 0xffffffff, rh = r >> 32;
    u64 bl = b & 0xffffffff, bh = b >> 32;
    u64 ll = rl * bl, lh = rl * bh, hl = rh * bl, hh = rh * bh;
    u64 mid = (ll >> 32) + (lh & 0xffffffff) + (hl & 0xffffffff);
    struct pmu_div_ctx d = {
        .hi = hh + (lh >> 32) + (hl >> 32) + (mid >> 32),
        .lo = (ll & 0xffffffff) | (mid << 32),
        .c = c,
    };

    bpf_loop(128, pmu_div_step, &d, 0);
    return d.q;
}

// pmu_mul_div returns a*b/c without wrapping, or 0 when c is 0. The common
// case, a product that fits in 64 bits, is one multiply and one divide.
static __always_inline u64 pmu_mul_div(u64 a, u64 b, u64 c)
{
    if (!c)
        return 0;
    if (!b || a <= ~0ULL / b)
        return a * b / c;
    u64 r = a % c;
    u64 tail = (r && r > ~0ULL / b) ? pmu_mul_hi_div(r, b, c) : r * b / c;
    return (a / c) * b + tail;
}

// pmu_advance folds one sched_switch read of every present counter (bit i
// of mask set) into st and writes the slice's deltas to out. It returns true
// when out holds measured deltas: the slice lies between two reads on this
// CPU in which every present counter succeeded and none of its counter,
// enabled or running values went backwards. Otherwise out is zero and the
// slice is unmeasured: a failed read drops the baseline, so the next good
// read only sets a new one, and counts accrued across the gap are charged
// to no one. Counters outside mask are not read and stay zero.
static __always_inline bool pmu_advance(struct pmu_cpu_state *st, u32 mask,
                                        const long err[PMU_NR_EVENTS],
                                        const struct pmu_read cur[PMU_NR_EVENTS],
                                        struct pmu_delta out[PMU_NR_EVENTS])
{
    bool measured = st->valid;

    for (int i = 0; i < PMU_NR_EVENTS; i++) {
        out[i].dc = out[i].de = out[i].dr = 0;
        if (!(mask & (1U << i)))
            continue;
        if (err[i]) {
            st->valid = 0;
            return false;
        }
        if (cur[i].counter < st->prev[i].counter ||
            cur[i].enabled < st->prev[i].enabled ||
            cur[i].running < st->prev[i].running)
            measured = false;
    }
    for (int i = 0; i < PMU_NR_EVENTS; i++) {
        if (!(mask & (1U << i)))
            continue;
        if (measured) {
            out[i].dc = cur[i].counter - st->prev[i].counter;
            out[i].de = cur[i].enabled - st->prev[i].enabled;
            out[i].dr = cur[i].running - st->prev[i].running;
        }
        st->prev[i] = cur[i];
    }
    st->valid = 1;
    return measured;
}

// pmu_acc is one process's counter totals on one CPU.
struct pmu_acc {
    u64 raw[PMU_NR_EVENTS];
    u64 estimate[PMU_NR_EVENTS];
    u64 enabled[PMU_NR_EVENTS];
    u64 running[PMU_NR_EVENTS];
    u64 unmeasured[PMU_NR_EVENTS];
};

// pmu_accumulate adds one measured slice to acc. Raw counts always add. A
// counter that ran for part of the slice adds its count scaled to the whole
// slice, per slice, since scaling a sum is not the sum of scaled slices; one
// that was enabled but never ran adds its enabled time as unmeasured.
static __always_inline void pmu_accumulate(struct pmu_acc *acc, u32 mask,
                                           const struct pmu_delta d[PMU_NR_EVENTS])
{
    for (int i = 0; i < PMU_NR_EVENTS; i++) {
        if (!(mask & (1U << i)))
            continue;
        acc->raw[i] += d[i].dc;
        acc->enabled[i] += d[i].de;
        acc->running[i] += d[i].dr;
        if (d[i].dr)
            acc->estimate[i] += pmu_mul_div(d[i].dc, d[i].de, d[i].dr);
        else
            acc->unmeasured[i] += d[i].de;
    }
}

#endif
