#!/usr/bin/env bash
# Runs inside a benchmark VM as root. The first node (`server`) is the control
# plane and runs containers too; the other joins it. `server` prints the
# arguments the other needs.
#   multi-setup.sh kt|swarm|k3s server
#   multi-setup.sh kt|swarm|k3s agent SERVER_IP [JOIN ARGS]
set -euo pipefail
orch=$1 role=$2 server=${3:-}
ip=$(ip -4 route get 1.1.1.1 | sed -nE 's/.* src ([0-9.]+).*/\1/p')
name=$(hostname)
case $orch in
kt)
	sysctl -qw net.ipv4.ip_forward=1
	mkdir -p /var/lib/kontiner /root/m
	if [[ ! -f /var/lib/kontiner.img ]]; then
		truncate -s 8G /var/lib/kontiner.img
		mkfs.btrfs -q /var/lib/kontiner.img
	fi
	mountpoint -q /var/lib/kontiner || mount -o loop /var/lib/kontiner.img /var/lib/kontiner
	if [[ $role == server ]]; then
		server=$ip
		[[ -d /root/m/data ]] || kt master init --data-dir /root/m/data >/dev/null
		systemd-run -q --unit=kt-master kt master serve --data-dir /root/m/data --listen :9433 --advertise "127.0.0.1,$ip"
		for _ in $(seq 100); do curl -ks -o /dev/null https://127.0.0.1:9433/ && break; sleep 0.1; done
		if [[ ! -d /root/m/op ]]; then
			kt master user create bench --role operator --data-dir /root/m/data --out /root/m/op >/dev/null
			kt context add bench --server https://127.0.0.1:9433 --credentials /root/m/op --use >/dev/null
		fi
		token() { kt node token create --ttl 30m --data-dir /root/m/data | awk '/^enrollment token/ {t=$NF} /^cluster CA:/ {c=$3} END {print t, c}'; }
		read -r t c < <(token)
	else
		t=${4:-} c=${5:-}
	fi
	[[ -f /var/lib/kontiner/cluster.json ]] ||
		kt node join --server "https://$server:9433" --name "$name" --token "$t" --ca-sha256 "$c" >/dev/null
	systemd-run -q --unit=kt-worker -p Delegate=yes -p KillMode=process kt worker run
	if [[ $role == server ]]; then echo "$ip $(token)"; fi
	;;
swarm)
	systemctl start docker
	state=$(docker info -f '{{.Swarm.LocalNodeState}}')
	if [[ $role == server ]]; then
		[[ $state == active ]] || docker swarm init --advertise-addr "$ip" >/dev/null
		echo "$ip $(docker swarm join-token -q worker)"
	else
		[[ $state == active ]] || docker swarm join --token "$4" "$server:2377" >/dev/null
	fi
	;;
k3s)
	mkdir -p /etc/rancher/k3s
	if [[ $role == server ]]; then
		echo 'disable: [traefik, metrics-server, servicelb, local-storage]' > /etc/rancher/k3s/config.yaml
		systemctl start k3s
		for _ in $(seq 200); do [[ -s /var/lib/rancher/k3s/server/node-token ]] && break; sleep 0.3; done
		echo "$ip $(cat /var/lib/rancher/k3s/server/node-token)"
	else
		rm -f /etc/rancher/k3s/config.yaml
		systemd-run -q --unit=k3s-agent -p Delegate=yes -p KillMode=process k3s agent --server "https://$server:6443" --token "$4"
	fi
	;;
esac
