#ifndef PMU_DELTA_H
#define PMU_DELTA_H

#define PMU_NR_EVENTS 3

// pmu_cpu_state is one CPU's counter baseline.
struct pmu_cpu_state {
    u64 prev[PMU_NR_EVENTS];
    u32 valid;
    u32 _pad;
};

// pmu_advance folds one sched_switch read of every counter into st and
// writes the slice's deltas to out. It returns true when out holds measured
// deltas: the slice lies between two reads on this CPU in which every
// counter succeeded and none went backwards. Otherwise out is zero and the
// slice is unmeasured: a failed read drops the baseline, so the next good
// read only sets a new one, and counts accrued across the gap are charged
// to no one.
static __always_inline bool pmu_advance(struct pmu_cpu_state *st,
                                        const long err[PMU_NR_EVENTS],
                                        const u64 cur[PMU_NR_EVENTS],
                                        u64 out[PMU_NR_EVENTS])
{
    bool measured = st->valid;

    for (int i = 0; i < PMU_NR_EVENTS; i++) {
        out[i] = 0;
        if (err[i]) {
            st->valid = 0;
            return false;
        }
        if (cur[i] < st->prev[i])
            measured = false;
    }
    for (int i = 0; i < PMU_NR_EVENTS; i++) {
        if (measured)
            out[i] = cur[i] - st->prev[i];
        st->prev[i] = cur[i];
    }
    st->valid = 1;
    return measured;
}

#endif
