#!/usr/bin/env python3
"""A launcher with worker processes, for --follow-children tests.

usage: workers.py <seconds> <manifest> <ready-file> [--exit-root-after S]
                  [--early-worker S]

The root starts 2 fork and 2 spawn workers, then forks a ~20 ms busy child
every 300 ms. Once <ready-file> exists (the test creates it after the agent
logged that its bootstrap is done) it starts one more fork worker, so that
worker is certainly created after the agent attached. Every process it
starts is appended to <manifest> as "role pid".

With --early-worker S one more fork worker starts with the late one and
exits after S seconds, long before the capture ends.

With --exit-root-after S the root exits at S seconds. Each worker notices
its parent changed and execs the rust workload, so samples taken after the
root's death have unmistakable frames (cpu_intensive_work) and comm
(rust-workload).
"""

import multiprocessing as mp
import os
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
RUST = os.path.join(HERE, "..", "rust", "target", "release", "rust-workload")


def record(manifest, role, pid):
    with open(manifest, "a") as f:
        f.write(f"{role} {pid}\n")


def spin(seconds):
    end = time.monotonic() + seconds
    x = 0
    while time.monotonic() < end:
        x += 1
    return x


def worker(deadline):
    parent = os.getppid()
    while time.time() < deadline:
        spin(0.05)
        time.sleep(0.005)
        if os.getppid() != parent:
            left = max(1, int(deadline - time.time()))
            os.execv(RUST, [RUST, str(left), "1"])
    os._exit(0)


def early(seconds):
    spin(seconds)
    os._exit(0)


def main():
    seconds, manifest, ready = float(sys.argv[1]), sys.argv[2], sys.argv[3]
    exit_root_after = None
    if "--exit-root-after" in sys.argv:
        exit_root_after = float(sys.argv[sys.argv.index("--exit-root-after") + 1])
    early_after = None
    if "--early-worker" in sys.argv:
        early_after = float(sys.argv[sys.argv.index("--early-worker") + 1])

    start = time.time()
    deadline = start + seconds
    record(manifest, "root", os.getpid())

    procs = []
    for ctx_name, role in (("fork", "fork"), ("spawn", "spawn")):
        ctx = mp.get_context(ctx_name)
        for _ in range(2):
            p = ctx.Process(target=worker, args=(deadline,))
            p.start()
            procs.append(p)
            record(manifest, role, p.pid)
    tracker = getattr(mp.resource_tracker._resource_tracker, "_pid", None)
    if tracker:
        record(manifest, "tracker", tracker)

    late_started = False
    while time.time() < deadline:
        if exit_root_after is not None and time.time() - start >= exit_root_after:
            os._exit(0)
        if not late_started and os.path.exists(ready):
            p = mp.get_context("fork").Process(target=worker, args=(deadline,))
            p.start()
            procs.append(p)
            record(manifest, "late", p.pid)
            late_started = True
            if early_after is not None:
                e = mp.get_context("fork").Process(target=early, args=(early_after,))
                e.start()
                procs.append(e)
                record(manifest, "early", e.pid)
        pid = os.fork()
        if pid == 0:
            spin(0.02)
            os._exit(0)
        record(manifest, "short", pid)
        os.waitpid(pid, 0)
        time.sleep(0.3)

    for p in procs:
        p.join(timeout=2)
        if p.is_alive():
            p.kill()


if __name__ == "__main__":
    main()
