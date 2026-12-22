#!/usr/bin/env bash
# Runs the two-node benchmark in the Incus VMs ktbench-m{1,2} (see README.md).
#   KT=path/to/static/kt scripts/bench/multi.sh OUTDIR [kt swarm k3s]
# The two VMs run one orchestrator at a time and are recreated from
# ktbench-base for each (KEEP=1 leaves the last pair up). If the host runs low on memory, they are stopped.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
out=${1:?usage: multi.sh OUTDIR [ORCH...]}; shift
orchs=("$@"); [[ $# -gt 0 ]] || orchs=(kt swarm k3s)
: "${KT:?set KT to a static kt binary}"
: "${IMAGE:=docker.io/nginxinc/nginx-unprivileged@sha256:65e3e85dbaed8ba248841d9d58a899b6197106c23cb0ff1a132b7bfe0547e4c0}"
: "${SUBNET:=10.200.228}" "${NET:=incusbr1}" "${CYCLES:=3}" "${LOSS_CYCLES:=2}" "${MIN_FREE_MIB:=600}"
vms=(ktbench-m1 ktbench-m2)
mem=(1536MiB 1024MiB) # the first also runs the control plane
mkdir -p "$out"

remove() { for vm in "${vms[@]}"; do incus delete --force "$vm" 2>/dev/null || true; done; }
watchdog() {
	while sleep 1; do
		free=$(awk '/^MemAvailable/ {print int($2/1024)}' /proc/meminfo)
		echo "$free" >> "$out/host-free-mib.log"
		if ((free < MIN_FREE_MIB)); then
			echo "host memory low (${free} MiB): stopping the VMs" >&2
			for vm in "${vms[@]}"; do incus stop --force "$vm" 2>/dev/null || true; done
			return
		fi
	done
}
wait_net() { for _ in $(seq 90); do incus exec "$1" -- ip -4 route get 1.1.1.1 >/dev/null 2>&1 && return; sleep 1; done; return 1; }

create() {
	local i=$1 vm=${vms[$1]}
	incus copy ktbench-base "$vm"
	incus config set "$vm" limits.cpu=2 limits.memory="${mem[i]}"
	incus config device override "$vm" eth0 ipv4.address="$SUBNET.$((131 + i))" >/dev/null
	incus start "$vm"
	wait_net "$vm"
	incus exec "$vm" -- systemctl is-system-running --wait >/dev/null || true # hostnamectl needs D-Bus
	incus file push -q "$here/multi-setup.sh" "$vm/root/"
	incus file push -q --mode 0755 "$KT" "$vm/usr/local/bin/kt"
	# Copies must not share identities or leftovers of the base VM.
	incus exec "$vm" -- sh -ec "hostnamectl set-hostname $vm; rm -f /etc/machine-id; systemd-machine-id-setup 2>/dev/null
		rm -rf /var/lib/rancher/k3s /etc/rancher/node /var/lib/docker/swarm /var/lib/docker/engine-id; sync"
}

watchdog & dog=$!
failed=0
trap 'kill $dog 2>/dev/null || true; [[ -n ${KEEP:-} ]] || remove' EXIT
for o in "${orchs[@]}"; do
	remove
	pids=()
	for i in 0 1; do create "$i" & pids+=($!); done
	for p in "${pids[@]}"; do wait "$p"; done
	python3 "$here/multi.py" "$o" "$IMAGE" "${vms[@]}" "$CYCLES" "$LOSS_CYCLES" > "$out/$o.json" || { echo "$o FAILED" >&2; failed=1; }
done
exit $failed
