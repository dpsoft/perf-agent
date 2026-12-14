#!/usr/bin/env bash
# The --gpu-max-workers manual test on a real GPU. Not run in CI.
#
#   test/gpu/quota_manual.sh SPEC [RECYCLE_SECS]
#
# Starts 64 CUDA workers (test/gpu/quota/workers.cu, forked before cuInit as
# gunicorn does) in grant mode under one root, runs perf-agent on that root
# with --follow-children --gpu --gpu-max-workers=SPEC, and reports:
#   - the agent's gpu_workers line (target, granted, charged, ...);
#   - how many workers mapped libcupti (active) against the target;
#   - that no dormant worker mapped libcupti;
#   - per-worker USS and GPU memory, n/a where a reading is missing.
# With RECYCLE_SECS, workers exit after their work and are replaced by fresh
# forks for that long, so grants have to move; the mapped count is sampled
# every 2 s and must never exceed the target.
#
# Needs: nvcc, nvidia-smi, the CUDA shim (SHIM, default
# shim/libperfagent-gpu-nvidia.so) and a perf-agent binary (PERF_AGENT,
# default ./perf-agent) that can load BPF (root, or setcap'd).
set -u
cd "$(dirname "$0")/../.."
SPEC=${1:?usage: quota_manual.sh SPEC [RECYCLE_SECS]}
RECYCLE=${2:-0}
N=${N:-64}
WORK_SECS=${WORK_SECS:-15}
SHIM=$(realpath "${SHIM:-shim/libperfagent-gpu-nvidia.so}")
PERF_AGENT=$(realpath "${PERF_AGENT:-./perf-agent}")
OUT=$(mktemp -d "${TMPDIR:-/tmp}/quota-manual.XXXXXX")
echo "output: $OUT"

nvcc -O2 -o "$OUT/workers" test/gpu/quota/workers.cu || exit 1

hold=1
[ "$RECYCLE" -gt 0 ] && hold=0
# Workers wait for the go file so they start after the agent attached.
# In its own session, so the whole tree can be signalled as one group.
setsid bash -c '
	while [ ! -e "$1/go" ]; do sleep 0.05; done
	exec env CUDA_INJECTION64_PATH="$2" PERFAGENT_GPU_ACTIVATION=grant \
		PERFAGENT_GPU_LOG="$1/shim.log" \
		"$1/workers" "$3" "$4" "$5" 20 5000 "$6"
' _ "$OUT" "$SHIM" "$N" "$WORK_SECS" "$hold" "$RECYCLE" >"$OUT/workers.out" 2>&1 &
root=$!
cleanup() { kill -TERM -- "-$root" 2>/dev/null; wait "$root" 2>/dev/null; }
trap cleanup EXIT

duration=$((WORK_SECS + RECYCLE + 15))
"$PERF_AGENT" --pid "$root" --follow-children --gpu --gpu-shim "$SHIM" \
	--gpu-max-workers="$SPEC" --duration "${duration}s" \
	--gpu-output "$OUT/gpu.pb.gz" >"$OUT/agent.log" 2>&1 &
agent=$!
ready=0
for _ in $(seq 1 300); do
	if grep -q "follow: delivering process lifecycle events" "$OUT/agent.log"; then
		ready=1
		break
	fi
	kill -0 "$agent" 2>/dev/null || break
	sleep 0.1
done
if [ "$ready" -ne 1 ]; then
	echo "FAIL: the agent never attached; workers not started. Agent log:"
	cat "$OUT/agent.log"
	exit 1
fi
touch "$OUT/go"

# The workers are the root's descendants; libcupti in a worker's maps means it
# activated CUPTI.
workers() { pgrep -P "$root" 2>/dev/null || true; }
mapped() {
	local n=0 p
	for p in $(workers); do
		grep -q libcupti "/proc/$p/maps" 2>/dev/null && n=$((n + 1))
	done
	echo "$n"
}

max_mapped=0
end=$(($(date +%s) + duration - 5))
while [ "$(date +%s)" -lt "$end" ]; do
	m=$(mapped)
	[ "$m" -gt "$max_mapped" ] && max_mapped=$m
	echo "$(date +%T) mapped=$m" >>"$OUT/samples.log"
	sleep 2
done

# One reading per worker: USS from smaps_rollup, GPU memory from nvidia-smi.
gpu=$(nvidia-smi --query-compute-apps=pid,used_memory --format=csv,noheader,nounits 2>/dev/null)
{
	echo "pid,libcupti,uss_mib,gpu_mib"
	for p in $(workers); do
		c=0
		grep -q libcupti "/proc/$p/maps" 2>/dev/null && c=1
		u=$(awk '/^Private_(Clean|Dirty):/{u+=$2}END{if (NR) printf "%.1f", u/1024}' "/proc/$p/smaps_rollup" 2>/dev/null)
		g=$(awk -F', ' -v P="$p" '$1==P{print $2}' <<<"$gpu")
		echo "$p,$c,${u:-n/a},${g:-n/a}"
	done
} >"$OUT/workers.csv"

wait "$agent"
agent_rc=$?
line=$(grep "follow: gpu_workers:" "$OUT/agent.log")
field() { sed -n "s/.* $1=\([0-9]*\).*/\1/p" <<<"$line"; }
target=$(field target)
granted=$(field granted)
final_mapped=$(tail -1 "$OUT/samples.log" | sed -n 's/.*mapped=\([0-9]*\).*/\1/p')
echo "$line"
echo "max libcupti-mapped workers at once: $max_mapped; at the last sample: ${final_mapped:-n/a}; granted: ${granted:-n/a}; target at the end: ${target:-n/a}"
echo "per-worker readings: $OUT/workers.csv ($(grep -c ',n/a' "$OUT/workers.csv") rows with a missing reading)"
grep "follow: gpu_worker:" "$OUT/agent.log" | head -5

status=0
fail() { echo "FAIL: $*"; status=1; }
[ "$agent_rc" -eq 0 ] || fail "perf-agent exited with $agent_rc (log: $OUT/agent.log)"
[ -n "$line" ] && [ -n "$target" ] && [ -n "$granted" ] || fail "no gpu_workers report line"
[ "$max_mapped" -ge 1 ] || fail "no worker activated CUPTI: this run shows nothing about the quota"
ready_workers=$(grep -c '^ready' "$OUT/workers.out")
[ "$ready_workers" -ge 1 ] || fail "no CUDA worker finished its work (workers.out)"
# In count mode the cap is N at every sample, recycling or not.
case "$SPEC" in
*%) ;;
*) [ "$max_mapped" -le "$SPEC" ] || fail "$max_mapped workers mapped libcupti at once; the cap is $SPEC" ;;
esac
# Without recycling every granted worker is still alive at the last sample,
# and exactly those map libcupti: the dormant ones never loaded it.
if [ "$RECYCLE" -eq 0 ] && [ -n "$granted" ]; then
	[ "${final_mapped:-x}" = "$granted" ] || fail "$final_mapped workers map libcupti but $granted were granted"
	[ "$max_mapped" -le "${target:-0}" ] || fail "$max_mapped workers mapped libcupti at once; the target is $target"
fi
[ "$status" -eq 0 ] && echo "PASS"
exit $status
