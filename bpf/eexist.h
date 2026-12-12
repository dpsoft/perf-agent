#ifndef PERF_AGENT_EEXIST_H
#define PERF_AGENT_EEXIST_H

// The decision for an insert into `followed` that found the TGID present.
// Pure, so it is unit-tested on the host (internal/proctree/eexist_test.go).
//
// - The entry is gone by the time it is read: a concurrent exit deleted it.
//   The caller retries its BPF_NOEXIST insert; nothing is re-inserted blindly.
// - Same generation: benign (bootstrap raced fork, or a repeated pass).
// - The stored generation is newer: the inserting task is a stale view of a
//   recycled TGID, so the stored lifetime stays.
// - The stored generation is older: it outlived its group, which the exit
//   program makes impossible; the newer lifetime replaces it, reported.
enum eexist_action {
    EEXIST_SAME = 0,
    EEXIST_KEEP_NEWER = 1,
    EEXIST_REPLACE = 2,
    EEXIST_VANISHED = 3,
};

static __always_inline int eexist_decide(int present, __u64 stored_start,
                                         __u64 new_start)
{
    if (!present)
        return EEXIST_VANISHED;
    if (stored_start == new_start)
        return EEXIST_SAME;
    if (stored_start > new_start)
        return EEXIST_KEEP_NEWER;
    return EEXIST_REPLACE;
}

#endif
