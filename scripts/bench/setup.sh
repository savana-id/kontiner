#!/usr/bin/env bash
# Runs inside a benchmark VM as root: starts ONE orchestrator, single node.
#   setup.sh kt|swarm|k3s
set -euo pipefail
case ${1:?usage: setup.sh kt|swarm|k3s} in
kt)
	sysctl -qw net.ipv4.ip_forward=1 # as install requires
	mkdir -p /var/lib/kontiner /root/m
	if [[ ! -f /var/lib/kontiner.img ]]; then
		# Same layout install.sh creates on a host without Btrfs.
		truncate -s 8G /var/lib/kontiner.img
		mkfs.btrfs -q /var/lib/kontiner.img
	fi
	mountpoint -q /var/lib/kontiner || mount -o loop /var/lib/kontiner.img /var/lib/kontiner
	ip=$(ip -4 route get 1.1.1.1 | sed -nE 's/.* src ([0-9.]+).*/\1/p')
	[[ -d /root/m/data ]] || kt master init --data-dir /root/m/data >/dev/null
	systemd-run -q --unit=kt-master kt master serve --data-dir /root/m/data --listen :9433 --advertise "127.0.0.1,$ip" --reconcile-interval "${KT_RECONCILE:-2s}"
	for _ in $(seq 100); do curl -ks -o /dev/null https://127.0.0.1:9433/ && break; sleep 0.1; done
	if [[ ! -d /root/m/op ]]; then
		kt master user create bench --role operator --data-dir /root/m/data --out /root/m/op >/dev/null
		kt context add bench --server https://127.0.0.1:9433 --credentials /root/m/op --use >/dev/null
		out=$(kt node token create --ttl 10m --data-dir /root/m/data)
		kt node join --server "https://$ip:9433" --name worker \
			--token "$(awk '/^enrollment token/ {print $NF}' <<<"$out")" \
			--ca-sha256 "$(awk '/^cluster CA:/ {print $3}' <<<"$out")" >/dev/null
	fi
	systemd-run -q --unit=kt-worker -p Delegate=yes -p KillMode=process kt worker run --sync-interval "${KT_SYNC:-2s}" --nodeport-mode "${KT_NODEPORTS:-proxy}"
	for _ in $(seq 100); do kt get nodes 2>/dev/null | grep -q ' Ready' && break; sleep 0.3; done
	kt get nodes
	;;
swarm)
	systemctl start docker
	docker info -f '{{.Swarm.LocalNodeState}}' | grep -qx active || docker swarm init >/dev/null
	docker node ls
	;;
k3s)
	# Kontiner and Swarm ship no ingress, metrics or LB here, so neither does k3s.
	mkdir -p /etc/rancher/k3s
	echo 'disable: [traefik, metrics-server, servicelb, local-storage]' > /etc/rancher/k3s/config.yaml
	systemctl start k3s
	for _ in $(seq 200); do k3s kubectl get nodes 2>/dev/null | grep -q ' Ready' && break; sleep 0.3; done
	for _ in $(seq 200); do k3s kubectl -n kube-system get deploy coredns >/dev/null 2>&1 && break; sleep 0.3; done
	k3s kubectl -n kube-system rollout status deploy/coredns --timeout=120s
	k3s kubectl get nodes
	;;
esac
