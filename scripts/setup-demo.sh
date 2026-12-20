#!/usr/bin/env bash
# One-machine Kontiner demo: a master and a worker on this host.
#
#   scripts/setup-demo.sh up        start (or resume) master and worker
#   scripts/setup-demo.sh tour      deploy the Redis sample Box, showing each kt command
#   scripts/setup-demo.sh monitoring  install Loki, Prometheus, and Grafana (kt setup monitoring)
#   scripts/setup-demo.sh vault     start Vault dev TLS, install the operator, and verify secret env
#   scripts/setup-demo.sh postgres  deploy PostgreSQL and run the replication check
#   scripts/setup-demo.sh postgres-check  insert on the primary and read from the standby
#   scripts/setup-demo.sh network   deploy box1 (foo, bar) and box2 (der, dor), then test
#                                   connections from inside: same Box allowed, cross-Box blocked
#   scripts/setup-demo.sh qemu      boot two workers in QEMU VMs (kt-vm1, kt-vm2), each on its
#                                   own subnet, and test the instance network across them
#   scripts/setup-demo.sh qemu-check  rerun the cross-worker network test
#   scripts/setup-demo.sh qemu-down   stop the VMs and remove their host network (disks kept)
#   scripts/setup-demo.sh status    show processes and nodes
#   scripts/setup-demo.sh restart   rebuild, purge, then up: a fresh demo
#   scripts/setup-demo.sh down      stop worker, its containers, VMs, and master
#   scripts/setup-demo.sh purge     down, then delete all demo state, the VMs,
#                                   and its network (internal IP, NodePort, firewall)
#
# Run as your normal user; sudo is used only for the worker and the VM network. Settings
# (environment variables):
#   PORT=9443                         master API port
#   DEMO_DIR=~/kontiner-demo          master state, credentials, logs, CLI config
#   WORKER_DIR=/mnt/btrfs/kontiner-demo   worker data (should be on Btrfs)
#   NODE=local                        worker node name
#   SYSTEM_WORKER=1                   reserve the local worker for system Boxes
#                                     (fresh monitoring/Vault-only demo defaults to 1)
#   SYSTEM_WORKER=0                   share one regular worker across all demo Boxes
#   ADVERTISE=localhost,127.0.0.1,<first IP>   names/IPs in the API certificate
#   WORKER_CPU=2 WORKER_MEMORY=4Gi    what the worker offers to workloads
#   ALLOW_NON_BTRFS=1                 lab only: worker data not on Btrfs
#   INSTALL_PATH=/usr/local/bin/kt    where up/restart install the CLI
#                                     (empty: do not install)
#   REDIS=1                           up/restart: deploy Redis and run the tour
#   POSTGRES=1                        run the PostgreSQL demo (defaults to up with no subcommand)
#   NETWORK=1                         up/restart: run the network isolation demo
#   MONITORING=1                      up/restart: kt setup monitoring
#   VAULT_DEMO=1                      up/restart: run the Vault demo
#   VAULT_DEMO_PORT=18200             Vault dev TLS port on the Kontiner bridge
#   VAULT_DEMO_API_URL=https://IP:9443  master URL reachable from the operator
#   QEMU=1                            up/restart: also run the two-VM test (qemu)
#   VM_NETS="192.168.201 192.168.202" the VMs' /24 networks: host .1, VM .10
#   VM_CPU=2 VM_MEMORY=2048           per VM (memory in MiB)
#   VM_DNS=1.1.1.1,8.8.8.8            resolvers inside the VMs
#   VM_IMAGE_URL=...                  VM image (default Ubuntu 24.04 cloud image,
#                                     cached in ~/.cache/kontiner-demo)
#
# The demo uses its own CLI config ($DEMO_DIR/config.json); to use it from
# your shell:  export KONTINER_CONFIG=$DEMO_DIR/config.json
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
K=$root/bin/kt
PORT=${PORT:-9443}
DEMO_DIR=${DEMO_DIR:-$HOME/kontiner-demo}
WORKER_DIR=${WORKER_DIR:-/mnt/btrfs/kontiner-demo}
NODE=${NODE:-local}
WORKER_CPU=${WORKER_CPU:-2}
WORKER_MEMORY=${WORKER_MEMORY:-4Gi}
INSTALL_PATH=${INSTALL_PATH-/usr/local/bin/kt}
ip=$(hostname -I 2>/dev/null | awk '{print $1}')
ADVERTISE=${ADVERTISE:-localhost,127.0.0.1${ip:+,$ip}}

M=$DEMO_DIR/master
vault_dir=$DEMO_DIR/vault
export KONTINER_CONFIG=$DEMO_DIR/config.json
server=https://127.0.0.1:$PORT

say() { printf '\033[1m==> %s\033[0m\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
alive() { [[ -f $1 ]] && kill -0 "$(cat "$1")" 2>/dev/null; }
alive_root() { [[ -f $1 ]] && sudo kill -0 "$(cat "$1")" 2>/dev/null; }

check() {
	[[ $(id -u) != 0 ]] || die "run as your normal user, not root (sudo is used where needed)"
	[[ -n $WORKER_DIR && $WORKER_DIR != / && -n $DEMO_DIR && $DEMO_DIR != / ]] || die "WORKER_DIR and DEMO_DIR must be set"
	command -v sudo >/dev/null || die "sudo is required for the worker"
}

# build compiles bin/kt from the current source and installs it as
# the kt on PATH, so the CLI never lags behind the master and worker.
build() {
	say "building kt"
	make -C "$root" build >/dev/null
	if [[ -n $INSTALL_PATH ]] && ! cmp -s "$K" "$INSTALL_PATH"; then
		say "installing $INSTALL_PATH"
		sudo install -m 0755 "$K" "$INSTALL_PATH"
	fi
}

start_master() {
	mkdir -p "$DEMO_DIR"
	if alive "$DEMO_DIR/master.pid"; then
		say "master already running (pid $(cat "$DEMO_DIR/master.pid"))"
		return
	fi
	if ss -ltn "sport = :$PORT" | grep -q LISTEN; then
		die "port $PORT is in use (sudo ss -ltnp 'sport = :$PORT' shows by whom); choose another: PORT=9444 $0 up"
	fi
	if [[ ! -d $M/master/pki ]]; then
		say "initializing master in $M"
		"$K" master init --data-dir "$M" >/dev/null
	fi
	say "starting master API on :$PORT (advertise $ADVERTISE)"
	nohup "$K" master serve --data-dir "$M" --listen ":$PORT" --advertise "$ADVERTISE" \
		> "$DEMO_DIR/master.log" 2>&1 &
	echo $! > "$DEMO_DIR/master.pid"
	for _ in $(seq 50); do
		grep -q 'listening' "$DEMO_DIR/master.log" 2>/dev/null && break
		alive "$DEMO_DIR/master.pid" || { cat "$DEMO_DIR/master.log" >&2; die "master exited"; }
		sleep 0.2
	done
	grep -q 'listening' "$DEMO_DIR/master.log" || die "master did not start; see $DEMO_DIR/master.log"

	if [[ ! -f $DEMO_DIR/alice/client.crt ]]; then
		"$K" master user create alice --role operator --data-dir "$M" --out "$DEMO_DIR/alice" >/dev/null
	fi
	"$K" context add demo --server "$server" --credentials "$DEMO_DIR/alice" --use >/dev/null
}

configure_worker_mode() {
	local joined_name= worker_mode=${SYSTEM_WORKER:-}
	case "$worker_mode" in
		""|0|1) ;;
		*) die "SYSTEM_WORKER must be 0 or 1" ;;
	esac
	if [[ $1 != restart ]] && sudo test -f "$WORKER_DIR/cluster.json"; then
		# kt writes this field in cluster.json on every successful join.
		joined_name=$(sudo sed -nE 's/.*"nodeName"[[:space:]]*:[[:space:]]*"([a-z0-9.-]+)".*/\1/p' "$WORKER_DIR/cluster.json")
		[[ $joined_name =~ ^[a-z0-9][a-z0-9.-]*$ ]] || die "cannot read worker identity in $WORKER_DIR"
	fi
	if [[ -z $worker_mode ]]; then
		worker_mode=0
		if [[ $joined_name == master-worker-node ]] ||
			[[ -z $joined_name && ${REDIS:-0} != 1 && ${POSTGRES:-0} != 1 && ${NETWORK:-0} != 1 && ( ${MONITORING:-0} == 1 || ${VAULT_DEMO:-0} == 1 ) ]]; then
			worker_mode=1
		fi
	fi
	if [[ $worker_mode == 1 ]]; then
		if [[ ${REDIS:-0} == 1 || ${POSTGRES:-0} == 1 || ${NETWORK:-0} == 1 ]]; then
			die "master-worker-node runs system Boxes; Redis/PostgreSQL/network need a regular worker. Start a fresh demo (deletes demo state): SYSTEM_WORKER=0 $0 restart"
		fi
		if [[ -n $joined_name && $joined_name != master-worker-node ]]; then
			die "worker data belongs to $joined_name; use fresh demo and worker directories for a dedicated system worker"
		fi
		NODE=master-worker-node
	elif [[ $joined_name == master-worker-node || $NODE == master-worker-node ]]; then
		die "master-worker-node requires SYSTEM_WORKER=1; use fresh demo and worker directories for a regular worker"
	elif [[ -n $joined_name ]]; then
		NODE=$joined_name
	fi
}

start_worker() {
	sudo -v # ask for the password once, before anything runs in the background
	sudo mkdir -p "$WORKER_DIR"
	if alive_root "$DEMO_DIR/worker.pid"; then
		say "worker already running (pid $(cat "$DEMO_DIR/worker.pid"))"
		return
	fi
	local joined=0 extra=()
	[[ ${ALLOW_NON_BTRFS:-} == 1 ]] && extra=(--allow-non-btrfs)
	if sudo test -f "$WORKER_DIR/cluster.json"; then
		joined=1
	else
		say "worker preflight"
		if ! sudo "$K" worker preflight --data-dir "$WORKER_DIR"; then
			[[ ${ALLOW_NON_BTRFS:-} == 1 ]] || die "preflight failed; fix the findings above (or ALLOW_NON_BTRFS=1 for a lab without Btrfs)"
		fi
	fi
	if [[ $NODE == master-worker-node ]]; then
		sudo "$K" master join-system-worker --data-dir "$M" --worker-data-dir "$WORKER_DIR" \
			--server "$server" --cpu "$WORKER_CPU" --memory "$WORKER_MEMORY"
	elif [[ $joined == 0 ]]; then
		say "joining worker $NODE"
		local out token fp
		out=$("$K" node token create --ttl 10m --data-dir "$M")
		token=$(awk '/^enrollment token/ {print $NF}' <<<"$out")
		fp=$(awk '/^cluster CA:/ {print $3}' <<<"$out")
		[[ -n $token && -n $fp ]] || die "could not read the enrollment token"
		sudo "$K" node join --server "$server" --token "$token" --ca-sha256 "$fp" \
			--name "$NODE" --data-dir "$WORKER_DIR" --cpu "$WORKER_CPU" --memory "$WORKER_MEMORY" >/dev/null
	fi
	say "starting worker $NODE ($WORKER_DIR)"
	# The shell, not root, writes the log, so it stays yours.
	# Advertise the host IP, not the 127.0.0.1 used to reach the master:
	# other workers (the QEMU VMs) route to this worker's instances through it.
	[[ -z $ip ]] || extra+=(--advertise "$ip")
	sudo nohup "$K" worker run --data-dir "$WORKER_DIR" "${extra[@]}" > "$DEMO_DIR/worker.log" 2>&1 &
	echo $! > "$DEMO_DIR/worker.pid"
	for _ in $(seq 60); do
		"$K" get nodes 2>/dev/null | awk -v n="$NODE" '$1 == n && $2 == "Ready" {f=1} END {exit !f}' && return
		alive_root "$DEMO_DIR/worker.pid" || { tail -20 "$DEMO_DIR/worker.log" >&2; die "worker exited"; }
		sleep 0.5
	done
	die "worker did not become Ready; see $DEMO_DIR/worker.log"
}

stop_all() {
	vm_stop
	if alive_root "$DEMO_DIR/worker.pid"; then
		say "stopping worker agent"
		sudo kill "$(cat "$DEMO_DIR/worker.pid")" || true
		for _ in $(seq 50); do alive_root "$DEMO_DIR/worker.pid" || break; sleep 0.2; done
		if alive_root "$DEMO_DIR/worker.pid"; then
			die "worker is still running; retry after it stops"
		fi
	fi
	rm -f "$DEMO_DIR/worker.pid"
	# The agent keeps containers on exit by design; the demo removes them.
	local r id containers
	for r in "$WORKER_DIR/runc" "$WORKER_DIR/bootstrap/runc"; do
		sudo test -d "$r" || continue
		containers=$(sudo runc --root "$r" list -q) || die "could not list containers in $r"
		for id in $containers; do
			say "removing container $id"
			sudo runc --root "$r" delete --force "$id" || die "could not remove container $id"
		done
	done
	if alive "$DEMO_DIR/master.pid"; then
		say "stopping master"
		kill "$(cat "$DEMO_DIR/master.pid")" || true
	fi
	rm -f "$DEMO_DIR/master.pid"
	if alive "$vault_dir/vault.pid"; then
		say "stopping Vault dev server"
		kill "$(cat "$vault_dir/vault.pid")" || true
		for _ in $(seq 50); do alive "$vault_dir/vault.pid" || break; sleep 0.2; done
	fi
	rm -f "$vault_dir/vault.pid"
	unmount_demo_material
}

# Direct runc deletion skips the executor's normal tmpfs cleanup.
unmount_demo_material() {
	local material fs
	if ! sudo test -d "$WORKER_DIR/instances"; then
		return 0
	fi
	sudo find "$WORKER_DIR/instances" -mindepth 2 -maxdepth 2 -type d -name material -print0 |
		while IFS= read -r -d '' material; do
			fs=$(sudo findmnt -rn -o FSTYPE --mountpoint "$material") || continue
			[[ $fs == tmpfs ]] || die "unexpected filesystem at $material ($fs)"
			say "unmounting $material"
			sudo umount -- "$material" || die "could not unmount $material"
		done
}

# remove_network undoes what the worker set up for the instance network:
# the bridge, the firewall tables, routes to other workers, Docker exceptions.
remove_network() {
	if ip link show kontiner0 >/dev/null 2>&1; then
		say "removing the instance network (kontiner0, nft tables inet/bridge kontiner)"
		sudo ip link del kontiner0 || true
	fi
	sudo nft delete table inet kontiner 2>/dev/null || true
	sudo nft delete table bridge kontiner 2>/dev/null || true
	sudo nft delete table inet kontiner_ct 2>/dev/null || true
	sudo nft delete table inet kontiner_nat 2>/dev/null || true
	sudo ip route flush proto 201 2>/dev/null || true
	if sudo iptables -n -L DOCKER-USER >/dev/null 2>&1; then
		for d in -s -d; do
			while sudo iptables -D DOCKER-USER "$d" 10.88.0.0/16 -j ACCEPT 2>/dev/null; do :; done
		done
	fi
}

purge() {
	stop_all
	remove_network
	vm_net_down
	if sudo test -d "$WORKER_DIR"; then
		say "deleting $WORKER_DIR"
		# Volumes are Btrfs subvolumes: delete them (deepest first) before the tree.
		if command -v btrfs >/dev/null; then
			sudo find "$WORKER_DIR" -xdev -depth -type d -inum 256 2>/dev/null |
				while read -r sv; do [[ $sv == "$WORKER_DIR" ]] || sudo btrfs subvolume delete "$sv" >/dev/null || true; done
		fi
		sudo rm -rf --one-file-system -- "$WORKER_DIR"
	fi
	say "deleting $DEMO_DIR"
	rm -rf "$DEMO_DIR"
}

status() {
	alive "$DEMO_DIR/master.pid" && echo "master: running (pid $(cat "$DEMO_DIR/master.pid"), $server)" || echo "master: stopped"
	alive_root "$DEMO_DIR/worker.pid" && echo "worker: running (pid $(cat "$DEMO_DIR/worker.pid"), $WORKER_DIR)" || echo "worker: stopped"
	if [[ -d $vault_dir ]]; then
		alive "$vault_dir/vault.pid" && echo "Vault dev: running (pid $(cat "$vault_dir/vault.pid"))" || echo "Vault dev: stopped"
	fi
	vm_status
	alive "$DEMO_DIR/master.pid" && "$K" get nodes || true
}

# show prints a kt command as you would type it, then runs it with the
# freshly built binary.
show() {
	shift # "kt": there for the call to read like the command
	printf '\n\033[1;36m$ kt %s\033[0m\n' "$*"
	"$K" "$@"
}

# monitoring installs the monitoring Box. Prometheus reaches the master on
# the host's first IP, which is in the API certificate (ADVERTISE).
monitoring() {
	say "monitoring: Loki, Prometheus, and Grafana as the monitoring Box (first install pulls three images)"
	if [[ -n $ip ]]; then
		show kt setup monitoring --master-url "https://$ip:$PORT"
	else
		show kt setup monitoring
	fi
}

# The dev root token is used only by the host-side provisioner. The operator
# authenticates to Vault with the mTLS identity issued for its system Box.
start_demo_vault() {
	local gateway=$1 port=$2
	if ! alive "$vault_dir/vault.pid"; then
		if ss -Hltn "sport = :$port" | grep -q .; then
			die "Vault dev port $port is in use; choose another with VAULT_DEMO_PORT"
		fi
		say "starting a temporary Vault dev server on the Kontiner bridge ($gateway:$port)"
		[[ -s $vault_dir/admin-token ]] || openssl rand -hex 32 > "$vault_dir/admin-token"
		VAULT_DEV_ROOT_TOKEN_ID=$(cat "$vault_dir/admin-token") nohup vault server \
			-dev -dev-tls -dev-no-store-token -dev-tls-cert-dir="$vault_dir" \
			-dev-listen-address="$gateway:$port" -dev-tls-san="$gateway" \
			> /dev/null 2> "$vault_dir/vault.log" &
		echo $! > "$vault_dir/vault.pid"
	fi
	for _ in $(seq 50); do
		if [[ -s $VAULT_CACERT ]] && vault status >/dev/null 2>&1; then
			return
		fi
		alive "$vault_dir/vault.pid" || die "Vault exited; see $vault_dir/vault.log"
		sleep 0.2
	done
	die "Vault did not become ready at $VAULT_ADDR; see $vault_dir/vault.log"
}

provision_demo_vault() {
	local role=$1
	local VAULT_TOKEN
	VAULT_TOKEN=$(cat "$vault_dir/admin-token")
	export VAULT_TOKEN
	if ! vault auth list -format=json | jq -e '.["cert/"].type == "cert"' >/dev/null; then
		vault auth enable cert >/dev/null
	fi
	vault policy write kontiner-demo-read - >/dev/null <<'EOF'
path "secret/data/kontiner/vault-demo/*" {
  capabilities = ["read"]
}
EOF
	vault write "auth/cert/certs/$role" \
		certificate=@"$M/master/pki/ca.crt" allowed_common_names="box:$role" \
		token_policies=kontiner-demo-read token_no_default_policy=true \
		token_ttl=2m token_max_ttl=5m >/dev/null
	vault kv put -mount=secret kontiner/vault-demo/app \
		DEMO_MESSAGE=hello-from-vault DEMO_REGION=lab >/dev/null
}

vault_demo() (
	umask 077
	alive "$DEMO_DIR/master.pid" && alive_root "$DEMO_DIR/worker.pid" || die "start the demo with $0 up first"
	local dep
	for dep in vault docker jq openssl; do
		command -v "$dep" >/dev/null || die "$dep is required for the Vault demo"
	done
	local gateway port=${VAULT_DEMO_PORT:-18200} api_url=${VAULT_DEMO_API_URL:-}
	[[ $port =~ ^[1-9][0-9]{0,4}$ ]] && (( port > 1023 && port <= 65535 )) || die "VAULT_DEMO_PORT must be between 1024 and 65535"
	if [[ -z $api_url ]]; then
		[[ -n $ip ]] || die "set VAULT_DEMO_API_URL to the master HTTPS URL reachable by workloads"
		api_url=https://$ip:$PORT
	fi
	for _ in $(seq 50); do
		gateway=$(ip -o -4 addr show dev kontiner0 2>/dev/null | awk 'NR == 1 {split($4, addr, "/"); print addr[1]}') || true
		[[ -z $gateway ]] || break
		sleep 0.2
	done
	[[ -n $gateway ]] || die "worker network is missing an IPv4 address on kontiner0"
	mkdir -p "$vault_dir"
	export VAULT_ADDR="https://$gateway:$port" VAULT_CACERT="$vault_dir/vault-ca.pem"
	export NO_PROXY="$gateway${NO_PROXY:+,$NO_PROXY}" no_proxy="$gateway${no_proxy:+,$no_proxy}"

	local name=external-secret-operator-vault tag=localhost/kontiner/external-secret-operator-vault:demo
	local package="$root/plugins/$name" descriptor="$vault_dir/$name.json"
	local build_dir digest role
	build_dir=$(mktemp -d "$vault_dir/image.XXXXXX")
	trap 'rm -rf -- "$build_dir"' EXIT
	say "building the Vault operator image and importing it into the worker cache"
	docker build -f "$package/Containerfile" -t "$tag" "$root"
	docker save -o "$build_dir/operator.tar" "$tag"
	digest=$(sudo "$K" image import --data-dir "$WORKER_DIR" "$build_dir/operator.tar")
	jq --arg image "${tag%:*}@$digest" '.image = $image' "$package/descriptor.json" > "$descriptor"
	cp "$package/manifest.yaml.tmpl" "$vault_dir/"

	start_demo_vault "$gateway" "$port"
	local setup_args=(--box vault-demo --descriptor "$descriptor"
		--api-url "$api_url" --vault-addr "$VAULT_ADDR" --vault-ca "$VAULT_CACERT" --vault-mount secret)
	role=$("$K" setup external-secret-operator-vault "${setup_args[@]}" --print | awk -F '"' '/^metadata:/ && !seen++ {print $2}')
	[[ $role == plugin-vault-vault-demo ]] || die "could not read the operator Box identity"
	say "configuring cert auth and a read-only Vault role for box:$role"
	provision_demo_vault "$role"
	show kt setup external-secret-operator-vault "${setup_args[@]}" --timeout 3m
	show kt apply -f "$root/scripts/samples/vault-demo.yaml" --wait --timeout 4m
	show kt get secrets --box vault-demo
	say "workload readiness verified both Vault environment variables"
)

postgres_demo() (
	umask 077
	alive "$DEMO_DIR/master.pid" && alive_root "$DEMO_DIR/worker.pid" || die "start the demo with $0 up first"
	local dep
	for dep in flock jq openssl; do
		command -v "$dep" >/dev/null || die "$dep is required for the PostgreSQL demo"
	done
	exec 9> "$DEMO_DIR/postgres-demo.lock"
	flock -n 9 || die "the PostgreSQL demo is already being set up"

	local boxes workloads secrets volumes creds
	boxes=$("$K" get boxes --output json)
	if jq -e 'any(.[]; .name == "postgres-ha")' <<< "$boxes" >/dev/null; then
		say "using the existing PostgreSQL Box"
		show kt get instances --box postgres-ha
		workloads=$("$K" get workloads --box postgres-ha --output json)
		if ! jq -e 'any(.[]; .name == "pg-primary" and .replicas > 0) and any(.[]; .name == "pg-standby" and .replicas > 0)' \
			<<< "$workloads" >/dev/null; then
			say "the write/read check requires both original PostgreSQL workloads; skipping it"
			return
		fi
		postgres_check
		return
	fi
	secrets=$("$K" get secret --box postgres-ha --output json)
	if jq -e 'any(.[]; .name == "pg-credentials")' <<< "$secrets" >/dev/null; then
		jq -e 'any(.[]; .name == "pg-credentials" and (.keys | index("admin_password") != null and index("replication_password") != null))' \
			<<< "$secrets" >/dev/null || die "pg-credentials must contain admin_password and replication_password"
	else
		volumes=$("$K" get volumes --output json)
		if jq -e 'any(.[]; .name == "pg-primary-data" or .name == "pg-standby-data")' <<< "$volumes" >/dev/null; then
			die "PostgreSQL demo volumes already exist; restore or provision the matching pg-credentials before starting the Box"
		fi
		creds=$(mktemp -d)
		trap 'rm -rf -- "$creds"' EXIT
		openssl rand -hex 32 > "$creds/admin"
		openssl rand -hex 32 > "$creds/replication"
		say "creating pg-credentials in Box postgres-ha"
		"$K" secret set postgres-ha pg-credentials --from-file "admin_password=$creds/admin" \
			--from-file "replication_password=$creds/replication" >/dev/null
		rm -rf -- "$creds"
		trap - EXIT
	fi

	show kt apply -f "$root/scripts/samples/postgres-active-passive.yaml" --wait
	postgres_check
	show kt get instances --box postgres-ha
)

postgres_psql() {
	local id=$1
	shift
	sudo runc --root "$WORKER_DIR/runc" exec --user 999:999 "$id" \
		psql -XAtq -v ON_ERROR_STOP=1 -U postgres -d postgres "$@"
}

postgres_check() (
	alive "$DEMO_DIR/master.pid" && alive_root "$DEMO_DIR/worker.pid" || die "start the demo with $0 up first"
	command -v jq >/dev/null || die "jq is required for the PostgreSQL check"
	sudo -v
	umask 077
	postgres_replication_check 2>&1 | tee -a -- "$DEMO_DIR/postgres-check.log"
)

postgres_replication_check() {
	say "waiting for WAL streaming on the local standby"
	local instances primary standby streaming=
	for _ in $(seq 90); do
		instances=$("$K" get instances --box postgres-ha --output json)
		primary=$(jq -r --arg node "$NODE" '[.[] | select(.node == $node and .workload == "pg-primary" and .ready and (.stopping != true))][0].id // empty' <<< "$instances")
		standby=$(jq -r --arg node "$NODE" '[.[] | select(.node == $node and .workload == "pg-standby" and .ready and (.stopping != true))][0].id // empty' <<< "$instances")
		if [[ -n $primary && -n $standby ]] && streaming=$(postgres_psql "$standby" \
			-c "SELECT pg_is_in_recovery() AND EXISTS (SELECT 1 FROM pg_stat_wal_receiver WHERE status = 'streaming');" 2>/dev/null) && [[ $streaming == t ]]; then
			break
		fi
		sleep 2
	done
	[[ $streaming == t ]] || die "could not verify WAL streaming on $NODE; run this check with both original PostgreSQL workloads active"

	local create_sql insert_sql select_sql inserted replicated row_id
	create_sql='CREATE TABLE IF NOT EXISTS public.kontiner_replication_demo (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, message text NOT NULL);'
	insert_sql="INSERT INTO public.kontiner_replication_demo (message) VALUES ('hello-from-primary') RETURNING id, message;"
	printf '\n[pg-primary] SQL\n%s\n%s\n' "$create_sql" "$insert_sql"
	inserted=$(postgres_psql "$primary" -c "$create_sql" -c "$insert_sql")
	row_id=${inserted%%|*}
	[[ $row_id =~ ^[0-9]+$ && $inserted == "$row_id|hello-from-primary" ]] || die "could not read the row inserted on pg-primary"
	printf '[pg-primary] Result\nid | message\n%s\n' "${inserted/|/ | }"

	select_sql="SELECT id, message FROM public.kontiner_replication_demo WHERE id = $row_id AND pg_is_in_recovery();"
	printf '\n[pg-standby] SQL\n%s\n' "$select_sql"
	for _ in $(seq 30); do
		if replicated=$(postgres_psql "$standby" -c "$select_sql" 2>/dev/null) && [[ $replicated == "$inserted" ]]; then
			printf '[pg-standby] Result\nid | message\n%s\n' "${replicated/|/ | }"
			return
		fi
		sleep 2
	done
	die "row $row_id was committed on pg-primary but was not visible on pg-standby within 60 seconds"
}

# network_demo deploys two Boxes, box1 (foo, bar) and box2 (der, dor), and
# checks from inside their instances that a Box reaches its own workloads by
# name and internal IP, and reaches neither the names nor the IPs of the other.
network_demo() (
	alive "$DEMO_DIR/master.pid" && alive_root "$DEMO_DIR/worker.pid" || die "start the demo with $0 up first"
	command -v jq >/dev/null || die "jq is required for the network demo"
	# box1/box2 are application Boxes: they need a worker other than
	# master-worker-node, which runs system Boxes only.
	if ! "$K" get nodes --output json | jq -e 'any(.[]; .name != "master-worker-node")' >/dev/null; then
		die "this demo's only worker is master-worker-node, which runs system Boxes only, so box1/box2 cannot be placed.
Start a fresh demo with a regular worker (deletes the current demo state):
  SYSTEM_WORKER=0 NETWORK=1 $0 restart"
	fi
	say "network: two Boxes, box1 (foo, bar) and box2 (der, dor); each workload answers HTTP on :8080 with its name"
	show kt apply -f "$root/scripts/samples/network-box1.yaml" --wait
	show kt apply -f "$root/scripts/samples/network-box2.yaml" --wait
	show kt get instances --box box1
	show kt get instances --box box2
	network_check
)

# net_instance BOX WORKLOAD [NODE] prints "ID IP" of a ready instance of a
# workload, on NODE when given.
net_instance() {
	"$K" get instances --box "$1" --output json | jq -r --arg w "$2" --arg n "${3:-}" \
		'first(.[] | select(.workload == $w and ($n == "" or .node == $n) and .ready and (.stopping != true) and (.ip // "") != "")) | "\(.id) \(.ip)"'
}

# net_get runs wget inside instance $1 against http://$2:8080/ with kt exec.
# busybox wget has no connect timeout, so the container's own timeout bounds
# it: a dropped connection reports "timed out" instead of hanging.
net_get() {
	local out rc=0
	out=$("$K" exec --timeout 15s "$1" -- timeout 5 wget -q -O - "http://$2:8080/" 2>&1) || rc=$?
	case $rc in
	0) printf '%s' "$out" ;;
	124 | 143) printf 'timed out after 5s%s' "${out:+: $out}"; return 1 ;;
	*) printf 'exit %s%s' "$rc" "${out:+: $out}"; return 1 ;;
	esac
}

# net_allowed ID TARGET WANT NOTE: from instance ID, TARGET must answer WANT
# (DNS may lag a moment). net_blocked ID TARGET NOTE: TARGET must not answer.
# They count into net_passed and net_failed; net_result reports the total.
net_allowed() {
	local out= i
	printf '\033[1;36m$ kt exec %s -- wget -qO- http://%s:8080/\033[0m   # %s: allowed\n' "$1" "$2" "$4"
	for i in 1 2 3; do
		out=$(net_get "$1" "$2") && [[ $out == "$3" ]] && break
		sleep 1
	done
	if [[ $out == "$3" ]]; then
		echo "  ok: answered \"$out\""
		net_passed=$((net_passed + 1))
	else
		echo "  FAIL: expected \"$3\", got: ${out:-no output}"
		net_failed=$((net_failed + 1))
	fi
}
net_blocked() {
	local out
	printf '\033[1;36m$ kt exec %s -- wget -qO- http://%s:8080/\033[0m   # %s: must be blocked\n' "$1" "$2" "$3"
	if out=$(net_get "$1" "$2"); then
		echo "  FAIL: reached it, answered \"$out\""
		net_failed=$((net_failed + 1))
	else
		echo "  ok: blocked (${out:-no answer})"
		net_passed=$((net_passed + 1))
	fi
}
net_result() {
	echo
	if ((net_failed > 0)); then
		die "$1: $net_failed of $((net_passed + net_failed)) checks failed (see 'sudo nft list ruleset')"
	fi
	say "$1: all $net_passed checks passed"
}

network_check() {
	local w id addr
	local -A ids=() ips=()
	for w in box1/foo box1/bar box2/der box2/dor; do
		id= addr=
		read -r id addr < <(net_instance "${w%/*}" "${w#*/}") || true
		[[ -n $id && -n $addr ]] || die "no ready instance of ${w#*/} in ${w%/*}"
		ids[${w#*/}]=$id ips[${w#*/}]=$addr
	done

	net_passed=0 net_failed=0
	say "inside box1: foo and bar reach each other"
	net_allowed "${ids[foo]}" bar bar "[foo] same Box"
	net_allowed "${ids[foo]}" bar.box1 bar "[foo] same Box"
	net_allowed "${ids[bar]}" "${ips[foo]}" foo "[bar] same Box"
	say "inside box2: der and dor reach each other"
	net_allowed "${ids[der]}" dor dor "[der] same Box"
	net_allowed "${ids[dor]}" "${ips[der]}" der "[dor] same Box"
	say "across Boxes: names do not resolve and internal IPs do not answer"
	net_blocked "${ids[foo]}" der "[foo] other Box"
	net_blocked "${ids[foo]}" der.box2 "[foo] other Box"
	net_blocked "${ids[foo]}" "${ips[der]}" "[foo] other Box"
	net_blocked "${ids[bar]}" "${ips[dor]}" "[bar] other Box"
	net_blocked "${ids[der]}" bar "[der] other Box"
	net_blocked "${ids[der]}" "${ips[foo]}" "[der] other Box"
	net_blocked "${ids[dor]}" "${ips[bar]}" "[dor] other Box"
	net_result "network isolation"
	cat <<EOF

Clean up:  kt delete bx box1 --wait ; kt delete bx box2 --wait
Rerun the checks:  $0 network
EOF
}

# ---------------------------------------------------------------------------
# Two workers in QEMU VMs, kt-vm1 and kt-vm2, each on its own subnet with this
# host as the router between them. Workers that are not on-link reach each
# other's instances through IP-in-IP (tunl0), which this test exercises:
#
#   bridge ktvm1  ${VM_NETS[0]}.1/24  <- host routes ->  bridge ktvm2  ${VM_NETS[1]}.1/24
#   kt-vm1        ${VM_NETS[0]}.10                       kt-vm2        ${VM_NETS[1]}.10
#
# Each VM is the Ubuntu 24.04 cloud image with a Btrfs data disk at
# /var/lib/kontiner and kt running as kontiner-worker.service. The VMs reach
# the master at https://$ip:$PORT and the internet through NAT on this host.

vm_dir=$DEMO_DIR/vms
VM_CACHE=${VM_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/kontiner-demo}
read -r -a VM_NETS <<< "${VM_NETS:-192.168.201 192.168.202}"
VM_CPU=${VM_CPU:-2}
VM_MEMORY=${VM_MEMORY:-2048}
VM_DNS=${VM_DNS:-1.1.1.1,8.8.8.8}

vm_ip() { echo "${VM_NETS[$1 - 1]}.10"; }
vm_ssh_opts=(-o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null
	-o LogLevel=ERROR -o ConnectTimeout=5)
# vm_ssh N COMMAND runs COMMAND on kt-vmN as user kt (passwordless sudo).
vm_ssh() {
	local i=$1
	shift
	ssh "${vm_ssh_opts[@]}" -i "$vm_dir/id_ed25519" "kt@$(vm_ip "$i")" "$@"
}

node_ready() {
	"$K" get nodes 2>/dev/null | awk -v n="$1" '$1 == n && $2 == "Ready" {f=1} END {exit !f}'
}

qemu_deps() {
	local dep
	for dep in qemu-system-x86_64 qemu-img curl ssh ssh-keygen sha256sum jq nft; do
		command -v "$dep" >/dev/null || die "$dep is required for the QEMU demo"
	done
	command -v genisoimage >/dev/null || command -v mkisofs >/dev/null || command -v xorriso >/dev/null ||
		die "genisoimage, mkisofs, or xorriso is required to build the cloud-init seed"
	[[ $(uname -m) == x86_64 ]] || die "the QEMU demo runs x86_64 VMs; this host is $(uname -m)"
	[[ -r /dev/kvm && -w /dev/kvm ]] || die "no access to /dev/kvm (add yourself to group kvm, then log in again)"
	((${#VM_NETS[@]} == 2)) || die "VM_NETS must name two /24 networks, e.g. \"192.168.201 192.168.202\""
	[[ -n $ip ]] || die "no host IP for the VMs to reach the master on"
	[[ ,$ADVERTISE, == *,"$ip",* ]] || die "ADVERTISE ($ADVERTISE) must include $ip, the master address the VMs use"
}

# vm_base_image downloads the cloud image once into VM_CACHE and checks it
# against Ubuntu's SHA256SUMS. It sets vm_base.
vm_base_image() {
	local url=${VM_IMAGE_URL:-https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img}
	local want
	vm_base=$VM_CACHE/${url##*/}
	[[ -s $vm_base ]] && return
	mkdir -p "$VM_CACHE"
	say "downloading $url (once, into $VM_CACHE)"
	curl -fL --progress-bar --proto '=https' --retry 3 -o "$vm_base.part" "$url"
	if [[ -z ${VM_IMAGE_URL:-} ]]; then
		want=$(curl -fsSL --proto '=https' "${url%/*}/SHA256SUMS" |
			awk -v f="${url##*/}" '$2 == f || $2 == "*" f {print $1}')
		if [[ -z $want ]] || ! sha256sum -c --quiet <<< "$want  $vm_base.part"; then
			rm -f "$vm_base.part"
			die "$url does not match its SHA256SUMS"
		fi
	fi
	mv "$vm_base.part" "$vm_base"
}

# vm_net_up creates the bridges and taps, NAT to the internet (never between
# the VMs: workers must see each other's real addresses), and lets the VMs
# through iptables FORWARD and to the master port when Docker or ufw filter.
vm_net_up() {
	local i net br tap rule
	sudo -v
	for i in 1 2; do
		net=${VM_NETS[i - 1]} br=ktvm$i tap=ktvm$i-tap
		if ! ip link show "$br" >/dev/null 2>&1; then
			if ip -4 -o addr show | awk -v p="$net." 'index($4, p) == 1 {f=1} END {exit !f}'; then
				die "$net.0/24 is already in use on this host; choose others with VM_NETS"
			fi
			say "creating bridge $br ($net.1/24) for kt-vm$i"
			sudo ip link add "$br" type bridge
		fi
		sudo ip addr replace "$net.1/24" dev "$br"
		sudo ip link set "$br" up
		if ! ip link show "$tap" >/dev/null 2>&1; then
			sudo ip tuntap add dev "$tap" mode tap user "$(id -un)"
		fi
		sudo ip link set "$tap" master "$br" up
	done
	if [[ $(sysctl -n net.ipv4.ip_forward) != 1 ]]; then
		say "enabling IPv4 forwarding on this host: it routes between the VMs"
		sudo sysctl -qw net.ipv4.ip_forward=1
	fi
	sudo nft -f - <<EOF
table ip kontiner_vms
delete table ip kontiner_vms
table ip kontiner_vms {
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr { ${VM_NETS[0]}.0/24, ${VM_NETS[1]}.0/24 } oifname != "ktvm*" masquerade
	}
}
EOF
	if sudo iptables -n -L FORWARD >/dev/null 2>&1; then
		for rule in "FORWARD -i ktvm+ -j ACCEPT" "FORWARD -o ktvm+ -j ACCEPT" \
			"INPUT -i ktvm+ -p tcp --dport $PORT -j ACCEPT"; do
			# shellcheck disable=SC2086 # the rule is split into words on purpose
			sudo iptables -C $rule 2>/dev/null || sudo iptables -I $rule
		done
	fi
}

vm_net_down() {
	local i rule
	for i in 1 2; do
		if ip link show "ktvm$i-tap" >/dev/null 2>&1; then sudo ip link del "ktvm$i-tap"; fi
		if ip link show "ktvm$i" >/dev/null 2>&1; then
			say "removing bridge ktvm$i"
			sudo ip link del "ktvm$i"
		fi
	done
	sudo nft delete table ip kontiner_vms 2>/dev/null || true
	if sudo iptables -n -L FORWARD >/dev/null 2>&1; then
		for rule in "FORWARD -i ktvm+ -j ACCEPT" "FORWARD -o ktvm+ -j ACCEPT" \
			"INPUT -i ktvm+ -p tcp --dport $PORT -j ACCEPT"; do
			# shellcheck disable=SC2086
			while sudo iptables -D $rule 2>/dev/null; do :; done
		done
	fi
}

# vm_seed writes the cloud-init NoCloud seed of kt-vmN: a static address, an
# ssh key for user kt, the worker prerequisites, and Btrfs on the data disk.
vm_seed() {
	local i=$1 d=$vm_dir/kt-vm$1 net=${VM_NETS[$1 - 1]}
	cat > "$d/meta-data" <<EOF
instance-id: kt-vm$i
local-hostname: kt-vm$i
EOF
	cat > "$d/network-config" <<EOF
version: 2
ethernets:
  eth0:
    match: { macaddress: "52:54:00:4b:00:0$i" }
    set-name: eth0
    addresses: [$net.10/24]
    routes: [{ to: default, via: $net.1 }]
    nameservers: { addresses: [${VM_DNS//,/, }] }
EOF
	cat > "$d/user-data" <<EOF
#cloud-config
users:
  - name: kt
    groups: [sudo]
    sudo: "ALL=(ALL) NOPASSWD:ALL"
    shell: /bin/bash
    lock_passwd: true
    ssh_authorized_keys: ["$(cat "$vm_dir/id_ed25519.pub")"]
package_update: true
packages: [runc, btrfs-progs, nftables, iproute2]
write_files:
  - path: /etc/sysctl.d/90-kontiner.conf
    content: "net.ipv4.ip_forward = 1\n"
  - path: /etc/modules-load.d/kontiner.conf
    content: "btrfs\nipip\n"
runcmd:
  - [sh, -ec, "modprobe btrfs; modprobe ipip; sysctl -q --system"]
  - [sh, -ec, "mkfs.btrfs -q -L kontiner /dev/vdb; mkdir -p /var/lib/kontiner; echo 'LABEL=kontiner /var/lib/kontiner btrfs defaults,nofail 0 0' >> /etc/fstab; mount /var/lib/kontiner"]
EOF
	local iso=(genisoimage)
	command -v genisoimage >/dev/null || iso=(mkisofs)
	command -v "${iso[0]}" >/dev/null || iso=(xorriso -as mkisofs)
	(cd "$d" && "${iso[@]}" -quiet -output seed.iso -volid cidata -joliet -rock user-data meta-data network-config)
}

vm_start() {
	local i=$1 n=kt-vm$1 d=$vm_dir/kt-vm$1
	if alive "$d/qemu.pid"; then
		say "VM $n already running (pid $(cat "$d/qemu.pid"))"
		return
	fi
	mkdir -p "$d"
	if [[ ! -f $d/root.qcow2 ]]; then
		say "creating VM $n ($(vm_ip "$i"), $VM_CPU CPU, $VM_MEMORY MiB, Btrfs data disk)"
		qemu-img create -q -f qcow2 -F qcow2 -b "$vm_base" "$d/root.qcow2" 16G
		qemu-img create -q -f qcow2 "$d/data.qcow2" 20G
		vm_seed "$i"
	fi
	say "starting VM $n (console: $d/console.log)"
	qemu-system-x86_64 -name "$n" -machine q35,accel=kvm -cpu host -smp "$VM_CPU" -m "$VM_MEMORY" \
		-drive "file=$d/root.qcow2,if=virtio,format=qcow2" \
		-drive "file=$d/data.qcow2,if=virtio,format=qcow2" \
		-drive "file=$d/seed.iso,if=virtio,format=raw,readonly=on" \
		-netdev "tap,id=net0,ifname=ktvm$i-tap,script=no,downscript=no" \
		-device "virtio-net-pci,netdev=net0,mac=52:54:00:4b:00:0$i" \
		-display none -serial "file:$d/console.log" -daemonize -pidfile "$d/qemu.pid"
}

# vm_ready waits for ssh and for cloud-init (packages, Btrfs, ipip) to finish.
vm_ready() {
	local i=$1 n=kt-vm$1 d=$vm_dir/kt-vm$1
	say "waiting for $n (first boot installs packages: a few minutes)"
	for _ in $(seq 150); do
		vm_ssh "$i" true 2>/dev/null && break
		alive "$d/qemu.pid" || die "VM $n exited; see $d/console.log"
		sleep 2
	done
	vm_ssh "$i" true || die "no ssh to $n at $(vm_ip "$i"); see $d/console.log"
	vm_ssh "$i" 'sudo cloud-init status --wait >/dev/null || true
		findmnt -rn -t btrfs /var/lib/kontiner >/dev/null && command -v runc nft >/dev/null && lsmod | grep -qw ipip' ||
		die "$n is not ready (Btrfs at /var/lib/kontiner, runc, nft, ipip); see: ssh -i $vm_dir/id_ed25519 kt@$(vm_ip "$i") sudo cloud-init status --long"
}

# vm_worker installs the current kt and the worker unit, joins kt-vmN once,
# and (re)starts kontiner-worker.service.
vm_worker() {
	local i=$1 n=kt-vm$1 sum changed=0
	sum=$(sha256sum "$K" | awk '{print $1}')
	if ! vm_ssh "$i" "echo '$sum  /usr/local/bin/kt' | sha256sum -c --status 2>/dev/null"; then
		say "installing kt on $n"
		vm_ssh "$i" 'cat > /tmp/kt && sudo install -m 0755 /tmp/kt /usr/local/bin/kt.new && sudo mv -f /usr/local/bin/kt.new /usr/local/bin/kt && rm -f /tmp/kt' < "$K"
		vm_ssh "$i" 'sudo tee /etc/systemd/system/kontiner-worker.service >/dev/null && sudo systemctl daemon-reload' \
			< "$root/examples/systemd/kontiner-worker.service"
		changed=1
	fi
	if ! vm_ssh "$i" 'sudo test -s /var/lib/kontiner/cluster.json'; then
		say "worker preflight on $n"
		vm_ssh "$i" 'sudo kt worker preflight --data-dir /var/lib/kontiner' || die "preflight failed on $n"
		say "joining worker $n"
		local out token fp
		out=$("$K" node token create --ttl 10m --data-dir "$M")
		token=$(awk '/^enrollment token/ {print $NF}' <<< "$out")
		fp=$(awk '/^cluster CA:/ {print $3}' <<< "$out")
		[[ -n $token && -n $fp ]] || die "could not read the enrollment token"
		vm_ssh "$i" "sudo kt node join --server $(printf %q "https://$ip:$PORT") --token $(printf %q "$token") \
			--ca-sha256 $(printf %q "$fp") --name $n --data-dir /var/lib/kontiner" >/dev/null
		changed=1
	fi
	if [[ $changed == 1 ]]; then
		vm_ssh "$i" 'sudo systemctl enable -q kontiner-worker && sudo systemctl restart kontiner-worker'
	else
		vm_ssh "$i" 'sudo systemctl enable -q --now kontiner-worker'
	fi
}

vm_stop() {
	local i d
	for i in 1 2; do
		d=$vm_dir/kt-vm$i
		if ! alive "$d/qemu.pid"; then
			rm -f "$d/qemu.pid"
			continue
		fi
		say "stopping VM kt-vm$i"
		timeout 15 ssh "${vm_ssh_opts[@]}" -i "$vm_dir/id_ed25519" "kt@$(vm_ip "$i")" sudo systemctl poweroff 2>/dev/null || true
		for _ in $(seq 60); do alive "$d/qemu.pid" || break; sleep 0.5; done
		if alive "$d/qemu.pid"; then kill "$(cat "$d/qemu.pid")" || true; fi
		rm -f "$d/qemu.pid"
	done
}

vm_status() {
	local i d
	[[ -d $vm_dir ]] || return 0
	for i in 1 2; do
		d=$vm_dir/kt-vm$i
		[[ -d $d ]] || continue
		if alive "$d/qemu.pid"; then
			echo "VM kt-vm$i: running (pid $(cat "$d/qemu.pid"), $(vm_ip "$i"))"
		else
			echo "VM kt-vm$i: stopped"
		fi
	done
}

# qemu_demo brings up the master (no local worker needed), both VMs, and
# their workers, then runs the cross-worker test.
qemu_demo() {
	qemu_deps
	start_master
	mkdir -p "$vm_dir"
	[[ -f $vm_dir/id_ed25519 ]] || ssh-keygen -q -t ed25519 -N '' -C kontiner-demo -f "$vm_dir/id_ed25519"
	vm_base_image
	vm_net_up
	local i
	for i in 1 2; do vm_start "$i"; done
	for i in 1 2; do
		vm_ready "$i"
		vm_worker "$i"
	done
	for _ in $(seq 90); do
		node_ready kt-vm1 && node_ready kt-vm2 && break
		sleep 1
	done
	node_ready kt-vm1 && node_ready kt-vm2 ||
		die "the VM workers did not become Ready; see: ssh -i $vm_dir/id_ed25519 kt@$(vm_ip 1) sudo journalctl -u kontiner-worker"
	show kt get nodes
	qemu_test
	cat <<EOF

VMs: ssh -i $vm_dir/id_ed25519 kt@$(vm_ip 1)   (kt-vm1; kt-vm2 is $(vm_ip 2))
     worker log: sudo journalctl -u kontiner-worker
Clean up:  kt delete bx cross1 --wait ; kt delete bx cross2 --wait
Rerun the checks:  $0 qemu-check     Stop the VMs: $0 qemu-down
EOF
}

# qemu_test places one replica of apple, berry (Box cross1), and cherry
# (Box cross2) on each VM worker and tests, across workers: the tunnel
# routes, same-Box reachability by IP and name, and cross-Box isolation.
qemu_test() (
	alive "$DEMO_DIR/master.pid" || die "start the demo with $0 qemu first"
	command -v jq >/dev/null || die "jq is required for the QEMU demo"
	local i n others
	for i in 1 2; do
		node_ready "kt-vm$i" || die "worker kt-vm$i is not Ready; start the VMs with $0 qemu"
	done
	# Two replicas spread one per worker; keep other workers out while placing.
	others=$("$K" get nodes --output json | jq -r '.[] | select((.name | test("^kt-vm[12]$") | not)
		and (.systemWorker or .cordoned or .draining or .fenced | not)) | .name')
	if [[ -n $others ]]; then
		trap 'for n in $others; do "$K" node uncordon "$n" >/dev/null || true; done' EXIT
		for n in $others; do
			say "cordoning $n while the test Boxes are placed (uncordoned right after)"
			"$K" node cordon "$n" >/dev/null
		done
	fi
	say "cross-worker network: cross1 (apple, berry) and cross2 (cherry), one replica of each on kt-vm1 and kt-vm2"
	show kt apply -f "$root/scripts/samples/network-vms-cross1.yaml" --wait
	show kt apply -f "$root/scripts/samples/network-vms-cross2.yaml" --wait
	if [[ -n $others ]]; then
		for n in $others; do "$K" node uncordon "$n" >/dev/null; done
		trap - EXIT
	fi
	show kt get instances --box cross1
	show kt get instances --box cross2

	local w id addr
	local -A ids=() ips=()
	for w in cross1/apple cross1/berry cross2/cherry; do
		for i in 1 2; do
			id= addr=
			read -r id addr < <(net_instance "${w%/*}" "${w#*/}" "kt-vm$i") || true
			[[ -n $id && -n $addr ]] || die "no ready instance of ${w#*/} on kt-vm$i; if a replica landed on another worker: kt delete bx ${w%/*} --wait, then $0 qemu-check"
			ids[${w#*/}$i]=$id ips[${w#*/}$i]=$addr
		done
	done

	net_passed=0 net_failed=0
	say "routes on each VM: the other worker's instance subnet goes through tunl0 (IP-in-IP)"
	local routes
	for i in 1 2; do
		printf '\033[1;36m[kt-vm%s]$ ip route show proto 201\033[0m\n' "$i"
		routes=$(vm_ssh "$i" ip route show proto 201) || true
		echo "${routes:-  (none)}"
		if grep -q "via $(vm_ip $((3 - i))) dev tunl0" <<< "$routes"; then
			echo "  ok: kt-vm$((3 - i)) is reached through tunl0"
			net_passed=$((net_passed + 1))
		else
			echo "  FAIL: no tunl0 route via $(vm_ip $((3 - i)))"
			net_failed=$((net_failed + 1))
		fi
	done
	say "same Box, across workers: instance IPs and names answer"
	net_allowed "${ids[apple1]}" "${ips[apple2]}" apple "[apple@kt-vm1 -> apple@kt-vm2] same Box"
	net_allowed "${ids[apple1]}" "${ips[berry2]}" berry "[apple@kt-vm1 -> berry@kt-vm2] same Box"
	net_allowed "${ids[berry2]}" "${ips[apple1]}" apple "[berry@kt-vm2 -> apple@kt-vm1] same Box"
	net_allowed "${ids[cherry2]}" "${ips[cherry1]}" cherry "[cherry@kt-vm2 -> cherry@kt-vm1] same Box"
	net_allowed "${ids[apple1]}" berry berry "[apple@kt-vm1] same Box, by name"
	net_allowed "${ids[berry2]}" apple.cross1 apple "[berry@kt-vm2] same Box, by name"
	say "other Box, across workers: names do not resolve and internal IPs do not answer"
	net_blocked "${ids[apple1]}" "${ips[cherry2]}" "[apple@kt-vm1 -> cherry@kt-vm2] other Box"
	net_blocked "${ids[cherry1]}" "${ips[berry2]}" "[cherry@kt-vm1 -> berry@kt-vm2] other Box"
	net_blocked "${ids[cherry2]}" "${ips[apple1]}" "[cherry@kt-vm2 -> apple@kt-vm1] other Box"
	net_blocked "${ids[apple1]}" cherry "[apple@kt-vm1] other Box, by name"
	net_blocked "${ids[berry2]}" cherry.cross2 "[berry@kt-vm2] other Box, by name"
	net_result "cross-worker network"
)

# tour deploys the Redis sample Box and walks through the everyday
# commands: apply, operations, get, describe, and logs.
tour() {
	local sample=scripts/samples/redis.yaml id
	cd "$root"
	say "tour: deploy the Redis sample Box ($sample)"
	show kt get nodes
	show kt apply -f "$sample" --dry-run
	show kt apply -f "$sample" --wait
	show kt get operations
	show kt get boxes
	show kt get workloads
	show kt get volumes
	show kt get instances
	show kt get services
	show kt describe box redis
	id=$("$K" get instances | awk '$2 == "redis" && $3 == "redis" {print $1; exit}')
	network_tour
	sleep 1 # give Redis a moment to write its startup lines
	# A log failure (say, a worker that is not reporting) is shown, not fatal.
	show kt logs redis --limit 10 || true
	show kt logs wk redis --limit 5 || true
	[[ -z $id ]] || show kt logs ins "$id" --limit 5 || true
	cat <<EOF

Try next (with KONTINER_CONFIG=$KONTINER_CONFIG):
  redis-cli -h 127.0.0.1 -p 30379 ping   Redis through its NodePort
  kt get instances --output json
  kt rollback box redis --wait     re-apply the last successful revision
  kt delete box redis --wait       remove the Box; volume redis-data is kept
EOF
}

# redis_ping sends PING to host:port and prints the reply: with redis-cli
# when installed, else over bash's /dev/tcp.
redis_ping() {
	if command -v redis-cli >/dev/null; then
		timeout 3 redis-cli -h "$1" -p "$2" ping
	else
		timeout 3 bash -c 'exec 3<>/dev/tcp/$1/$2 && printf "PING\r\n" >&3 && head -c 7 <&3 | tr -d "\r+"' _ "$1" "$2"
	fi
}

# network_tour shows the Redis instance's network from the host: its
# internal IP, the NodePort that exposes it, and the firewall that keeps the
# host (and other Boxes) off the internal IP.
network_tour() {
	local ipaddr port
	ipaddr=$("$K" get instances | awk '$2 == "redis" && $3 == "redis" && $6 ~ /^10\./ {print $6; exit}')
	port=$("$K" get services | awk '$1 == "redis" && $2 == "redis" {for (i = 3; i <= NF; i++) if ($i ~ /^3[0-2][0-9][0-9][0-9]$/) {print $i; exit}}')
	say "network: Redis has internal IP ${ipaddr:-?}, exposed on NodePort ${port:-?}"
	echo "Only instances in Box redis reach ${ipaddr:-the internal IP} (or the name \`redis\`); other Boxes and this host do not."
	if [[ -n $port ]]; then
		printf '\n\033[1;36m$ redis-cli -h 127.0.0.1 -p %s ping\033[0m   # NodePort: open from the host\n' "$port"
		# The worker opens the port on its next poll of the master: retry briefly.
		local i
		for i in 1 2 3 4 5 6; do
			redis_ping 127.0.0.1 "$port" 2>/dev/null && break
			[[ $i == 6 ]] && echo "(no answer: is the worker's NodePort proxy running? see $DEMO_DIR/worker.log)"
			sleep 1
		done
	fi
	if [[ -n $ipaddr ]]; then
		printf '\n\033[1;36m$ redis-cli -h %s -p 6379 ping\033[0m   # internal IP: blocked from the host\n' "$ipaddr"
		if redis_ping "$ipaddr" 6379 2>/dev/null; then
			echo "UNEXPECTED: the host reached the internal IP; check 'sudo nft list table inet kontiner'"
		else
			echo "blocked (timed out), as intended"
		fi
	fi
}

check
if [[ $# == 0 && ${POSTGRES:-0} == 1 ]]; then
	set -- up
fi
case ${1:-} in
up | restart)
	configure_worker_mode "$1"
	build # before stopping anything: a failed build leaves the demo running
	[[ $1 == restart ]] && purge
	start_master
	start_worker
	echo
	status
	cat <<EOF

Kontiner demo is up. Use it from this shell with:
  export KONTINER_CONFIG=$KONTINER_CONFIG
  $K get nodes
  $K apply -f hello.yaml --wait
Logs: $DEMO_DIR/master.log, $DEMO_DIR/worker.log
Stop: $0 down    (state kept; "up" resumes)   Delete everything: $0 purge
EOF
	[[ ${MONITORING:-0} != 1 ]] || monitoring
	[[ ${VAULT_DEMO:-0} != 1 ]] || vault_demo
	[[ ${POSTGRES:-0} != 1 ]] || postgres_demo
	[[ ${NETWORK:-0} != 1 ]] || network_demo
	[[ ${REDIS:-0} != 1 ]] || tour
	[[ ${QEMU:-0} != 1 ]] || qemu_demo
	;;
tour) tour ;;
monitoring) monitoring ;;
vault) vault_demo ;;
postgres) postgres_demo ;;
postgres-check) postgres_check ;;
network) network_demo ;;
qemu)
	build
	qemu_demo
	;;
qemu-check) qemu_test ;;
qemu-down)
	vm_stop
	vm_net_down
	;;
status) status ;;
down) stop_all ;;
purge) purge ;;
*)
	sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
	;;
esac
