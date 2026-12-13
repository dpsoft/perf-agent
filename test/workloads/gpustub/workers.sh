#!/bin/sh
# Starts GPU-free stub workers under one root, for the --gpu-max-workers
# end-to-end tests.
#
#   workers.sh STUB OUTDIR N LAUNCHES LINGER_MS [WAVES] [RECYCLE_S TOTAL_S]
#
# Waits for OUTDIR/go1, then starts N stubs (each: LAUNCHES launches 20 ms
# apart, then LINGER_MS before exiting). With WAVES=2 it waits for OUTDIR/go2
# and starts N more. With RECYCLE_S, each of the first wave's slots restarts
# its stub every time it exits, until TOTAL_S seconds have passed.
#
# Each stub's stderr goes to OUTDIR/w<wave>-<slot>-<k>.log; .t0 holds its
# start (written before the launch) and .t its start and end, written as soon
# as it exits, in CLOCK_REALTIME ns. A running stub has a .t0 and no .t.
# The activation mode (PERFAGENT_GPU_ACTIVATION) and any other stub setting
# come from the environment.
set -u
STUB=$1 OUT=$2 N=$3 LAUNCHES=$4 LINGER=$5 WAVES=${6:-1} RECYCLE=${7:-0} TOTAL=${8:-0}

run_one() { # wave slot k
	base="$OUT/w$1-$2-$3"
	# The stub lingers until LINGER_MS or EOF on stdin, so its stdin is a fifo
	# this shell itself holds open (read-write, so opening never blocks) for
	# as long as the stub runs: no helper process, nothing to kill.
	mkfifo "$base.fifo"
	exec 3<>"$base.fifo"
	# Start before the launch, end as soon as the stub exits: a stub still
	# running has a .t0 and no .t.
	date +%s%N >"$base.t0"
	"$STUB" "$LAUNCHES" 20000 8 "$LINGER" <"$base.fifo" 2>"$base.log"
	echo "$(cat "$base.t0") $(date +%s%N)" >"$base.t"
	exec 3>&-
	rm -f "$base.fifo"
}

slot() { # wave slot
	if [ "$RECYCLE" -gt 0 ]; then
		end=$(($(date +%s) + TOTAL))
		k=0
		while [ "$(date +%s)" -lt "$end" ]; do
			run_one "$1" "$2" "$k"
			k=$((k + 1))
		done
	else
		run_one "$1" "$2" 0
	fi
}

wave() { # wave
	while [ ! -e "$OUT/go$1" ]; do sleep 0.05; done
	i=1
	while [ "$i" -le "$N" ]; do
		slot "$1" "$i" &
		i=$((i + 1))
	done
}

wave 1
if [ "$WAVES" -ge 2 ]; then wave 2; fi
wait
