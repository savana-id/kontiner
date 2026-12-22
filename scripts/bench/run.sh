#!/usr/bin/env bash
# Runs the benchmark in the Incus VMs ktbench-{kt,swarm,k3s} (see README.md).
#   scripts/bench/run.sh OUTDIR [kt swarm k3s]
#   KT_SYNC=200ms KT_RECONCILE=200ms scripts/bench/run.sh OUTDIR kt   # shorter polls
# SPEED_ONLY=1 skips the crash tests, HEAL_ONLY=1 the speed tests.
# Speed tests run with only one VM up. The crash tests mostly wait, so they
# run two at a time at the end.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
out=${1:?usage: run.sh OUTDIR [ORCH...]}; shift
orchs=("$@"); [[ $# -gt 0 ]] || orchs=(kt swarm k3s)
: "${IMAGE:=docker.io/nginxinc/nginx-unprivileged@sha256:65e3e85dbaed8ba248841d9d58a899b6197106c23cb0ff1a132b7bfe0547e4c0}"
mkdir -p "$out"

down() { incus stop --timeout 60 "ktbench-$1" || incus stop --force "ktbench-$1"; }
up() {
	local vm=ktbench-$1
	incus start "$vm"
	for _ in $(seq 90); do incus exec "$vm" -- ip -4 route get 1.1.1.1 >/dev/null 2>&1 && break; sleep 1; done
	incus file push -q "$here/setup.sh" "$here/bench.py" "$here/orch.py" "$vm/root/"
	incus exec "$vm" --env KT_SYNC="${KT_SYNC:-2s}" --env KT_RECONCILE="${KT_RECONCILE:-2s}" --env KT_NODEPORTS="${KT_NODEPORTS:-auto}" -- bash /root/setup.sh "$1"
}
bench() { incus exec "ktbench-$1" -- timeout 900 python3 /root/bench.py "$1" "$IMAGE" "$2" "$3" > "$out/$1-$2.json"; }

for o in "${orchs[@]}"; do incus stop --timeout 60 "ktbench-$o" 2>/dev/null || true; done
for o in "${orchs[@]}"; do
	[[ ${HEAL_ONLY:-} != 1 ]] || break
	up "$o"
	bench "$o" speed 3 || echo "$o speed FAILED" >&2
	down "$o"
done
heal() {
	local o
	for o in "$@"; do
		up "$o"
		bench "$o" heal 2 || echo "$o heal FAILED" >&2
		down "$o"
	done
}
[[ ${SPEED_ONLY:-} != 1 ]] || exit 0
heal "${orchs[0]}" &
heal "${orchs[@]:1}" &
wait
