//go:build ignore
#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_tracing.h>
#include "followed.h"
#include "pmu_delta.h"

// Task state flags from linux/sched.h -> // https://github.com/torvalds/linux/blob/v6.1/include/linux/sched.h#L84
#define TASK_INTERRUPTIBLE   0x00000001
#define TASK_UNINTERRUPTIBLE 0x00000002

// Simplified task state classification
#define STATE_RUNNING         0  // Was running, got preempted
#define STATE_INTERRUPTIBLE   1  // Voluntary sleep (mutex, sleep())
#define STATE_UNINTERRUPTIBLE 2  // I/O wait (D state)

struct cpu_stat_s {
    u32 cpu;
    u64 busy;
    u64 total;
    u64 timestamp;
};

struct pid_stat_s {
    u32 tgid;
    u32 _pad0;           // Alignment padding
    u64 delta_ns;        // On-CPU time
    u64 runq_latency_ns; // Runqueue wait time (wakeup to switch)
    u64 timestamp;
    u8 prev_state;       // Why switched out: 0=running, 1=sleep, 2=io
    u8 preempt;          // Was preempted?
    u8 _pad1[6];         // Alignment padding to 8-byte boundary
};

// Hardware perf counter readers (userspace attaches perf FDs to these maps)
struct {
    __uint(type, BPF_MAP_TYPE_PERF_EVENT_ARRAY);
    __type(key, u32);
    __type(value, u32);
    __uint(max_entries, 128);
} cpu_cycles_reader SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERF_EVENT_ARRAY);
    __type(key, u32);
    __type(value, u32);
    __uint(max_entries, 128);
} cpu_instructions_reader SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERF_EVENT_ARRAY);
    __type(key, u32);
    __type(value, u32);
    __uint(max_entries, 128);
} cache_misses_reader SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERF_EVENT_ARRAY);
    __type(key, u32);
    __type(value, u32);
    __uint(max_entries, 128);
} branch_misses_reader SEC(".maps");

// Per-process counter totals, per CPU, keyed by TGID. Counts accumulate
// here rather than through rb, so a full ring cannot lose them. Not
// preallocated: each entry holds a value per possible CPU, so a full map
// would take max_entries times that at load, however few processes run.
struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_HASH);
    __uint(map_flags, BPF_F_NO_PREALLOC);
    __type(key, u32);
    __type(value, struct pmu_acc);
    __uint(max_entries, 16384);
} pmu_acc_map SEC(".maps");

// pmu_stats counts what the totals miss. A read error drops the CPU's
// baseline; a gap is a slice charged to no one, with its enabled time when
// the leader's is known; an insert failure is a slice whose process had no
// room in pmu_acc_map.
struct pmu_stats {
    u64 read_errors;
    u64 gaps;
    u64 gap_enabled_ns;
    u64 insert_failures;
};

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __type(key, u32);
    __type(value, struct pmu_stats);
    __uint(max_entries, 1);
} pmu_stats_map SEC(".maps");

// Per-CPU counter baselines, one validity domain per CPU.
struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __type(key, u32);
    __type(value, struct pmu_cpu_state);
    __uint(max_entries, 1);
} pmu_state SEC(".maps");

// Set by userspace to stop the sched_switch handler at shutdown. The
// handler runs inside an RCU read-side section, so once userspace has set
// this and waited out a grace period, no handler can submit again.
struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __type(key, u32);
    __type(value, u32);
    __uint(max_entries, 1);
} pmu_frozen SEC(".maps");

// Per-CPU count of pid_stat_s records submitted to rb.
struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __type(key, u32);
    __type(value, u64);
    __uint(max_entries, 1);
} rb_submitted SEC(".maps");

// The events present in each CPU's perf group, bit i for event i in
// pmu_delta.h's order; 0 means hardware counters are off. Set from userspace.
struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __type(key, u32);
    __type(value, u32);
    __uint(max_entries, 1);
} hw_counters_enabled SEC(".maps");

// read_counter reads one counter on this CPU into *val; *err is the
// helper's result.
static __always_inline void read_counter(void *reader_map, u32 cpu, long *err, struct pmu_read *val)
{
    struct bpf_perf_event_value v = {};

    *err = bpf_perf_event_read_value(reader_map, cpu, &v, sizeof(v));
    val->counter = v.counter;
    val->enabled = v.enabled;
    val->running = v.running;
}

// System-wide mode: when true, profile all processes; when false, use PID filter
const volatile bool system_wide = false;

// Follow mode (--follow-children): admit a task iff its TGID is in the
// shared `followed` map, which userspace replaces with the tracker's map.
// When false the existing PID check is unchanged.
const volatile bool follow_mode = false;

// Ring buffer for host-wide CPU stats
struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, 256 * 1024);
} rb SEC(".maps");

// Filter: tracked TGIDs (used when system_wide=false)
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 1024);
    __type(key, u32);
    __type(value, u8);
} pid_filter SEC(".maps");

// Last seen timestamp per CPU
struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, 128);
    __type(key, u32);
    __type(value, u64);
} last_seen SEC(".maps");

// Wakeup timestamps for runqueue latency calculation
// Key: pid, Value: timestamp when sched_wakeup occurred
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 10240);
    __type(key, u32);
    __type(value, u64);
} wakeup_ts SEC(".maps");

// Per-PID runqueue latency (stored when task starts running, used when it stops)
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 10240);
    __type(key, u32);
    __type(value, u64);
} pid_runq_latency SEC(".maps");

#define PF_KTHREAD 0x00200000 /* I am a kernel thread */

// Helper: classify task state
static __always_inline u8 classify_task_state(unsigned int state)
{
    if (state & TASK_INTERRUPTIBLE) {
        return STATE_INTERRUPTIBLE;
    } else if (state & TASK_UNINTERRUPTIBLE) {
        return STATE_UNINTERRUPTIBLE;
    }
    return STATE_RUNNING;
}

// Track when a task becomes runnable (for runqueue latency calculation)
SEC("tp_btf/sched_wakeup")
int BPF_PROG(handle_wakeup, struct task_struct *p)
{
    u32 tgid = BPF_CORE_READ(p, tgid);
    
    // Check if we should track this process
    if (follow_mode ? !followed_has_task(p)
                    : (!system_wide && !bpf_map_lookup_elem(&pid_filter, &tgid)))
        return 0;
    
    // Skip kernel threads
    u32 flags = BPF_CORE_READ(p, flags);
    if (flags & PF_KTHREAD)
        return 0;
    
    u32 pid = BPF_CORE_READ(p, pid);
    u64 ts = bpf_ktime_get_ns();
    
    // Store wakeup timestamp for this pid
    bpf_map_update_elem(&wakeup_ts, &pid, &ts, BPF_ANY);
    
    return 0;
}

// Also handle newly created tasks
SEC("tp_btf/sched_wakeup_new")
int BPF_PROG(handle_wakeup_new, struct task_struct *p)
{
    u32 tgid = BPF_CORE_READ(p, tgid);
    
    // Check if we should track this process
    if (follow_mode ? !followed_has_task(p)
                    : (!system_wide && !bpf_map_lookup_elem(&pid_filter, &tgid)))
        return 0;
    
    // Skip kernel threads
    u32 flags = BPF_CORE_READ(p, flags);
    if (flags & PF_KTHREAD)
        return 0;
    
    u32 pid = BPF_CORE_READ(p, pid);
    u64 ts = bpf_ktime_get_ns();
    
    // Store wakeup timestamp for this pid
    bpf_map_update_elem(&wakeup_ts, &pid, &ts, BPF_ANY);
    
    return 0;
}

static __always_inline int on_switch(bool preempt, struct task_struct *prev, struct task_struct *next)
{
    u64 now = bpf_ktime_get_ns();
    u32 cpu = bpf_get_smp_processor_id();

    // Read hardware counter deltas (if enabled)
    u32 key = 0;
    u32 *hw_enabled = bpf_map_lookup_elem(&hw_counters_enabled, &key);

    struct pmu_delta hw[PMU_NR_EVENTS] = {};
    u32 mask = hw_enabled ? *hw_enabled : 0;
    bool measured = false;
    if (mask) {
        struct pmu_cpu_state *st = bpf_map_lookup_elem(&pmu_state, &key);
        struct pmu_stats *stats = bpf_map_lookup_elem(&pmu_stats_map, &key);
        if (st && stats) {
            long err[PMU_NR_EVENTS] = {};
            struct pmu_read cur[PMU_NR_EVENTS] = {};
            if (mask & 1)
                read_counter(&cpu_cycles_reader, cpu, &err[0], &cur[0]);
            if (mask & 2)
                read_counter(&cpu_instructions_reader, cpu, &err[1], &cur[1]);
            if (mask & 4)
                read_counter(&cache_misses_reader, cpu, &err[2], &cur[2]);
            if (mask & 8)
                read_counter(&branch_misses_reader, cpu, &err[3], &cur[3]);
            bool had_baseline = st->valid;
            u64 prev_enabled = st->prev[0].enabled;
            measured = pmu_advance(st, mask, err, cur, hw);
            if (!st->valid) {
                stats->read_errors++;
                if (had_baseline)
                    stats->gaps++;
            } else if (had_baseline && !measured) {
                stats->gaps++;
                if (cur[0].enabled > prev_enabled)
                    stats->gap_enabled_ns += cur[0].enabled - prev_enabled;
            }
        }
    }

    // last_seen is a PERCPU_ARRAY: every slot exists from load time, holding
    // 0, so the lookup never returns NULL. 0 means no switch has been seen on
    // this CPU yet, and now - 0 would be the time since boot (#236).
    u64 *last_ts = bpf_map_lookup_elem(&last_seen, &cpu);
    u64 delta = (last_ts && *last_ts) ? now - *last_ts : 0;

    // --- Handle NEXT task coming ON-CPU ---
    // Calculate runqueue latency (time from wakeup to now)
    u32 next_pid = BPF_CORE_READ(next, pid);
    u32 next_tgid = BPF_CORE_READ(next, tgid);
    if (next_pid != 0) {
        u64 *wake_ts = bpf_map_lookup_elem(&wakeup_ts, &next_pid);
        if (wake_ts) {
            u64 runq_lat = now - *wake_ts;
            // Store runqueue latency for this pid (will be used when it goes off-CPU)
            bpf_map_update_elem(&pid_runq_latency, &next_pid, &runq_lat, BPF_ANY);
            // Clean up wakeup timestamp
            bpf_map_delete_elem(&wakeup_ts, &next_pid);
        }
    }

    // --- Handle PREV task going OFF-CPU ---
    u32 prev_pid = BPF_CORE_READ(prev, pid);
    if (prev_pid != 0) {
        u32 tgid = BPF_CORE_READ(prev, tgid);

        // Read task state early - needed for both event emission and enqueue tracking
        unsigned int prev_state = BPF_CORE_READ(prev, __state);
        u8 prev_state_classified = classify_task_state(prev_state);

        // Single condition: track if not kernel thread AND (system-wide OR in filter)
        bool should_track = true;
        
        if (follow_mode) {
            should_track = followed_has_task(prev);
        } else if (system_wide) {
            u32 flags = BPF_CORE_READ(prev, flags);
            if (flags & PF_KTHREAD) {
                should_track = false;
            }
        } else {
            should_track = bpf_map_lookup_elem(&pid_filter, &tgid) != NULL;
        }

        if (should_track) {
            struct pid_stat_s *ps = bpf_ringbuf_reserve(&rb, sizeof(*ps), 0);
            if (ps) {
                ps->tgid = tgid;
                ps->delta_ns = delta;

                // Get runqueue latency that was stored when this task started running
                u64 *runq_lat = bpf_map_lookup_elem(&pid_runq_latency, &prev_pid);
                ps->runq_latency_ns = runq_lat ? *runq_lat : 0;
                if (runq_lat) {
                    bpf_map_delete_elem(&pid_runq_latency, &prev_pid);
                }

                ps->timestamp = now;

                // Use pre-computed task state classification
                ps->prev_state = prev_state_classified;
                ps->preempt = preempt ? 1 : 0;

                bpf_ringbuf_submit(ps, 0);

                u64 *submitted = bpf_map_lookup_elem(&rb_submitted, &key);
                if (submitted)
                    *submitted += 1;
            }

            if (measured) {
                struct pmu_acc *acc = bpf_map_lookup_elem(&pmu_acc_map, &tgid);
                if (!acc) {
                    struct pmu_acc zero = {};
                    bpf_map_update_elem(&pmu_acc_map, &tgid, &zero, BPF_NOEXIST);
                    acc = bpf_map_lookup_elem(&pmu_acc_map, &tgid);
                }
                if (acc) {
                    pmu_accumulate(acc, mask, hw);
                } else {
                    struct pmu_stats *stats = bpf_map_lookup_elem(&pmu_stats_map, &key);
                    if (stats)
                        stats->insert_failures++;
                }
            }

            // Track enqueue time for preempted tasks (for runqueue latency measurement)
            // When a task is preempted while still runnable, it goes back to the runqueue
            // without going through sched_wakeup, so we record the timestamp here
            if (preempt || prev_state_classified == STATE_RUNNING) {
                bpf_map_update_elem(&wakeup_ts, &prev_pid, &now, BPF_ANY);
            }
        }
    }

    // Always update timestamp
    bpf_map_update_elem(&last_seen, &cpu, &now, BPF_ANY);
    return 0;
}

SEC("tp_btf/sched_switch")
int BPF_PROG(handle_switch, bool preempt, struct task_struct *prev, struct task_struct *next)
{
    u32 key = 0;
    u32 *frozen = bpf_map_lookup_elem(&pmu_frozen, &key);
    if (!frozen || *frozen)
        return 0;
    return on_switch(preempt, prev, next);
}

char LICENSE[] SEC("license") = "GPL";
