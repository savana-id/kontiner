#!/bin/sh
# Install the CLI or a Kontiner systemd service on Linux (amd64 and arm64).
#
#   curl -fsSL https://raw.githubusercontent.com/savana-id/kontiner/vX.Y.Z/install.sh | sh -s -- --version vX.Y.Z
#
# Options (or environment variables):
#   --version vX.Y.Z   KONTINER_VERSION       release to install (default: latest)
#   --bin-dir DIR      KONTINER_INSTALL_DIR   install directory (default: /usr/local/bin,
#                                             with sudo when not root)
#   --btrfs-image SIZE (master/worker)    if the worker data directory is not on
#                      Btrfs, create a sparse Btrfs image of SIZE (e.g. 30G) at
#                      DIR.img, add it to /etc/fstab, and mount it at DIR
#                      (master and worker installs add btrfs-progs with
#                      apt-get or dnf when the btrfs tool is missing)
#   --no-firewall      (master/worker) leave an active ufw as it is
#   --open-nodeports   (master/worker) also open NodePorts 30000-32767/tcp in ufw
#   KONTINER_RELEASES_URL  a mirror laid out like GitHub Releases
#                          (default https://github.com/savana-id/kontiner/releases)
#
# "latest" is resolved to one tag first; the binary and SHA256SUMS then both
# come from that tag, along with any systemd units. Downloads use HTTPS only (TLS 1.2+, no redirect to
# plain HTTP) with curl or wget alike. The binary is replaced only after its
# SHA-256 matches SHA256SUMS, it runs here, and it reports the tag's version;
# checksum and version failures leave the installed binary as it was.
set -eu

version=${KONTINER_VERSION:-latest}
bin_dir=${KONTINER_INSTALL_DIR:-}
releases=${KONTINER_RELEASES_URL:-https://github.com/savana-id/kontiner/releases}
releases=${releases%/}
mode=cli
address= server= fingerprint= node_name= worker_dir= btrfs_image= no_btrfs_image= advertise= credentials=
no_firewall= open_nodeports= use_sudo=
config_dir=/etc/kontiner
unit_dir=/etc/systemd/system
fstab=/etc/fstab
ufw_before=/etc/ufw/before.rules

die() { echo "kt install: $*" >&2; exit 1; }
usage() {
	cat <<'USAGE'
Usage: install.sh [--version vX.Y.Z] [--bin-dir DIR] [--server URL --credentials DIR]
       install.sh master [--address IPv4] [--advertise NAMES] [--version vX.Y.Z] [--worker-data-dir DIR] [--btrfs-image SIZE | --no-btrfs-image] [--no-firewall | --open-nodeports]
       install.sh worker --server URL --ca-sha256 SHA256 [--name NODE] [--version vX.Y.Z] [--worker-data-dir DIR] [--btrfs-image SIZE | --no-btrfs-image] [--no-firewall | --open-nodeports]
  --version  release to install (default: latest; env KONTINER_VERSION)
  --bin-dir  CLI install directory (default: /usr/local/bin, with sudo when not root; env KONTINER_INSTALL_DIR)
  --server, --credentials  CLI: also add and select a "master" context for the
             API at URL with ca.crt, client.crt, client.key from DIR
  --address  master: IPv4 that workers and clients use (default: this host's
             private IPv4, asked for when there are several and a terminal is
             attached; an installed master keeps its own while this host
             still has it, and otherwise moves to the new one)
  --advertise  master: extra DNS names or IPs for the API certificate,
             comma-separated (e.g. kontiner.lab.example)
  --btrfs-image  size of the Btrfs image made when the worker data directory is
             not on Btrfs (default 30G): a sparse file at DIR.img, listed in
             /etc/fstab and mounted at DIR
  --no-btrfs-image  fail instead when the data directory is not on Btrfs
  --no-firewall  leave an active ufw unchanged (default: allow the API port on
             a master, instance DNS and forwarding on kontiner0, and IP-in-IP
             between workers)
  --open-nodeports  also allow Service NodePorts (30000-32767/tcp) in ufw
  first worker setup reads the token from the terminal or KONTINER_JOIN_TOKEN
USAGE
}

while [ $# -gt 0 ]; do
	case $1 in
	master | worker) [ "$mode" = cli ] || die "choose one service role"; mode=$1; shift ;;
	--address) [ $# -ge 2 ] || die "--address needs a value"; address=$2; shift 2 ;;
	--server) [ $# -ge 2 ] || die "--server needs a value"; server=$2; shift 2 ;;
	--ca-sha256) [ $# -ge 2 ] || die "--ca-sha256 needs a value"; fingerprint=$2; shift 2 ;;
	--name) [ $# -ge 2 ] || die "--name needs a value"; node_name=$2; shift 2 ;;
	--advertise) [ $# -ge 2 ] || die "--advertise needs a value"; advertise=$2; shift 2 ;;
	--credentials) [ $# -ge 2 ] || die "--credentials needs a directory"; credentials=$2; shift 2 ;;
	--worker-data-dir) [ $# -ge 2 ] || die "--worker-data-dir needs a value"; worker_dir=$2; shift 2 ;;
	--btrfs-image) [ $# -ge 2 ] || die "--btrfs-image needs a size"; btrfs_image=$2; shift 2 ;;
	--btrfs-image=*) btrfs_image=${1#*=}; shift ;;
	--no-btrfs-image) no_btrfs_image=1; shift ;;
	--no-firewall) no_firewall=1; shift ;;
	--open-nodeports) open_nodeports=1; shift ;;
	--version) [ $# -ge 2 ] || die "--version needs a value"; version=$2; shift 2 ;;
	--version=*) version=${1#*=}; shift ;;
	--bin-dir) [ $# -ge 2 ] || die "--bin-dir needs a value"; bin_dir=$2; shift 2 ;;
	--bin-dir=*) bin_dir=${1#*=}; shift ;;
	-h | --help) usage; exit 0 ;;
	*) die "unknown option $1" ;;
	esac
done

case $mode in
cli)
	[ -z "$address$advertise$fingerprint$node_name$worker_dir$btrfs_image$no_btrfs_image$no_firewall$open_nodeports" ] || die "choose master or worker for service options"
	if [ -n "$server$credentials" ]; then
		[ -n "$server" ] && [ -n "$credentials" ] || die "--server and --credentials go together"
		case $server in https://*) ;; *) die "--server must be an https:// URL" ;; esac
		for f in ca.crt client.crt client.key; do
			[ -r "$credentials/$f" ] || die "$credentials/$f is missing or unreadable"
		done
		credentials=$(cd "$credentials" && pwd) || die "cannot open $credentials"
	fi
	if [ -z "$bin_dir" ]; then
		# Replacing the service's kt alone would look like an upgrade of it.
		for role in master worker; do
			[ ! -e "$unit_dir/kontiner-$role.service" ] ||
				die "this host runs the Kontiner $role. To upgrade it, name it: ... | sudo sh -s -- $role --version vX.Y.Z (for a separate kt command, pass --bin-dir DIR)"
		done
		bin_dir=/usr/local/bin
		if [ "$(id -u)" != 0 ] && ! { [ -d "$bin_dir" ] && [ -w "$bin_dir" ]; }; then
			command -v sudo >/dev/null 2>&1 || die "$bin_dir needs root and there is no sudo: run as root, or pass --bin-dir DIR"
			use_sudo=1
		fi
	fi
	;;
master | worker)
	[ "$(id -u)" = 0 ] || die "run service setup as root (for example: sudo sh install.sh $mode ...)"
	bin_dir=${bin_dir:-/usr/local/bin}
	[ "$bin_dir" = /usr/local/bin ] || die "systemd units expect /usr/local/bin/kt"
	command -v systemctl >/dev/null 2>&1 || die "systemctl is required for service setup"
	command -v flock >/dev/null 2>&1 || die "flock is required for service setup"
	mkdir -p "$config_dir"
	exec 9> "$config_dir/install.lock"
	flock -n 9 || die "another Kontiner service installer is running"
	;;
esac

ipv4() {
	printf '%s\n' "$1" | awk -F. '
		NR != 1 || NF != 4 { bad=1 }
		{ for (i=1; i<=NF; i++) if ($i !~ /^[0-9]+$/ || $i > 255 || length($i) > 3 || (length($i) > 1 && $i ~ /^0/)) bad=1 }
		END { exit (bad || NR != 1) }'
}

# Read a single setting without executing the EnvironmentFile as shell code.
setting() {
	[ -f "$1" ] || return 0
	awk -v key="$2" '
		$0 ~ "^[[:space:]]*" key "[[:space:]]*=" { value=substr($0,index($0,"=")+1) }
		END {
			sub(/^[[:space:]]+/,"",value); sub(/[[:space:]]+$/,"",value)
			quote=substr(value,1,1)
			if (length(value)>=2 && (quote=="\"" || quote==sprintf("%c",39)) && substr(value,length(value))==quote)
				value=substr(value,2,length(value)-2)
			print value
		}' "$1"
}

# RFC 1918 addresses only.
private_ipv4() {
	case $1 in
	10.* | 192.168.*) return 0 ;;
	172.*)
		second=${1#172.}
		second=${second%%.*}
		[ "$second" -ge 16 ] 2>/dev/null && [ "$second" -le 31 ]
		;;
	*) return 1 ;;
	esac
}

# This host's private IPv4 addresses, best first, one "ADDRESS DEVICE" per
# line: the default route's source address when private, then private
# addresses on physical-looking interfaces (container and VM bridges such as
# kontiner0 and docker0 are skipped).
private_ipv4s() {
	command -v ip >/dev/null 2>&1 || return 0
	{
		ip -4 -o route get 1.1.1.1 2>/dev/null | awk '{
			for (i = 1; i < NF; i++) { if ($i == "src") src = $(i + 1); if ($i == "dev") dev = $(i + 1) }
			if (src != "") print src, dev
			exit
		}' | while read -r addr dev; do
			if private_ipv4 "$addr"; then echo "$addr $dev"; fi
		done
		ip -4 -o addr show scope global 2>/dev/null | awk '{ split($4, a, "/"); print $2, a[1] }' |
			while read -r dev addr; do
				case $dev in kontiner* | docker* | br-* | virbr* | veth* | incusbr* | lxdbr* | cni* | flannel* | tailscale* | wg*) continue ;; esac
				if private_ipv4 "$addr"; then echo "$addr $dev"; fi
			done
	} | awk '!seen[$1]++'
}

# The master address for a new install: the only or best private IPv4, or,
# when there are several and a terminal is attached, the one the operator picks.
choose_master_address() {
	candidates=$(private_ipv4s)
	[ -n "$candidates" ] || die "no private IPv4 found on this host; pass --address with the IPv4 workers reach"
	count=$(printf '%s\n' "$candidates" | wc -l)
	first=$(printf '%s\n' "$candidates" | awk 'NR == 1 { print $1 }')
	if [ "$count" -eq 1 ]; then
		address=$first
		echo "kt install: using private IPv4 $address as the master address (pass --address to choose another)"
		return 0
	fi
	if ! terminal; then
		address=$first
		others=$(printf '%s\n' "$candidates" | awk 'NR > 1 { printf "%s%s", sep, $1; sep = ", " }')
		echo "kt install: using private IPv4 $address as the master address; this host also has $others (pass --address to choose another)"
		return 0
	fi
	{
		echo "kt install: this host has several private IPv4 addresses; choose the one workers and clients reach:"
		printf '%s\n' "$candidates" | awk '{ printf "  %d) %-15s  %s%s\n", NR, $1, $2, NR == 1 ? ", default" : "" }'
	} >&2
	while :; do
		printf 'Master address [1]: ' >&2
		IFS= read -r picked </dev/tty || die "no master address chosen; pass --address"
		picked=${picked:-1}
		case $picked in
		*[!0-9]*) ;;
		*)
			if [ "$picked" -ge 1 ] && [ "$picked" -le "$count" ]; then
				address=$(printf '%s\n' "$candidates" | awk -v n="$picked" 'NR == n { print $1 }')
				echo "kt install: using private IPv4 $address as the master address"
				return 0
			fi
			;;
		esac
		echo "kt install: enter a number from 1 to $count" >&2
	done
}

# Whether this host holds IPv4 address $1 (assumed so when ip cannot tell).
local_ipv4() {
	command -v ip >/dev/null 2>&1 || return 0
	held=$(ip -4 -o addr show 2>/dev/null) || return 0
	printf '%s\n' "$held" | awk -v want="$1" '{ for (i = 1; i < NF; i++) if ($i == "inet") { split($(i + 1), a, "/"); if (a[1] == want) found = 1 } } END { exit !found }'
}

terminal() { [ -t 2 ] && { : </dev/tty; } 2>/dev/null; }

# Set KEY=VALUE in env file $1, replacing the first KEY line or appending one.
set_setting() {
	awk -v key="$2" -v v="$3" '
		$0 ~ "^[[:space:]]*" key "[[:space:]]*=" { if (!done) print key "=" v; done = 1; next }
		{ print }
		END { if (!done) print key "=" v }' "$1" > "$work/setting.env" &&
		install -m 0644 "$work/setting.env" "$1"
}

on_btrfs() { [ "$(stat -f -c %T "$1" 2>/dev/null)" = btrfs ]; }

# Back the worker data directory with a loop-mounted Btrfs image file. Safe to
# rerun: an existing image or fstab entry for the directory is reused, and a
# directory that already holds data is never mounted over.
provision_btrfs_image() {
	image=$worker_dir.img
	command -v mkfs.btrfs >/dev/null 2>&1 || install_btrfs_progs
	for tool in stat truncate mkfs.btrfs mount; do
		command -v "$tool" >/dev/null 2>&1 || die "$worker_dir is not on Btrfs and $tool is missing: install btrfs-progs, or mount Btrfs there yourself"
	done
	[ -z "$(ls -A "$worker_dir")" ] || die "$worker_dir is not on Btrfs and is not empty; move its contents away so a Btrfs image can be mounted there (or pass --no-btrfs-image)"
	existing=
	[ ! -f "$fstab" ] || existing=$(awk -v dir="$worker_dir" '$1 !~ /^#/ && $2 == dir { print $1 }' "$fstab")
	[ -z "$existing" ] || [ "$existing" = "$image" ] || die "$fstab already mounts $existing at $worker_dir; mount it or remove that entry"
	if [ -e "$image" ]; then
		echo "kt install: reusing the Btrfs image $image"
	else
		echo "kt install: creating a $btrfs_image Btrfs image at $image"
		size_k=${btrfs_image%?}
		case $btrfs_image in *M) size_k=$((size_k * 1024)) ;; *G) size_k=$((size_k * 1048576)) ;; *T) size_k=$((size_k * 1073741824)) ;; esac
		avail_k=$(df -Pk "${image%/*}" 2>/dev/null | awk 'NR == 2 { print $4 }')
		if [ -n "$avail_k" ] && [ "$avail_k" -lt "$size_k" ]; then
			echo "kt install: warning: only $((avail_k / 1048576))G free for a $btrfs_image image; it is sparse, but writes fail once the disk is full (pass --btrfs-image with a smaller size)" >&2
		fi
		truncate -s "$btrfs_image" "$image" || { rm -f "$image"; die "cannot create $image"; }
		chmod 0600 "$image"
		mkfs.btrfs -q "$image" || { rm -f "$image"; die "mkfs.btrfs failed for $image"; }
	fi
	if [ -z "$existing" ]; then
		printf '%s %s btrfs loop,nofail 0 0\n' "$image" "$worker_dir" >> "$fstab" || die "cannot update $fstab"
		echo "kt install: added $worker_dir to $fstab"
	fi
	systemctl daemon-reload
	mount "$worker_dir" || die "cannot mount $image at $worker_dir"
	on_btrfs "$worker_dir" || die "$worker_dir is still not on Btrfs after mounting $image"
	echo "kt install: mounted Btrfs at $worker_dir"
}

# mkfs.btrfs (for the image) and the btrfs tool (volumes, snapshots, and
# replication; preflight checks for it) come from btrfs-progs.
install_btrfs_progs() {
	if command -v apt-get >/dev/null 2>&1; then
		echo "kt install: installing btrfs-progs with apt-get (the worker needs the btrfs tool)"
		DEBIAN_FRONTEND=noninteractive apt-get install -y -q btrfs-progs >/dev/null 2>&1 || {
			DEBIAN_FRONTEND=noninteractive apt-get update -q >/dev/null 2>&1 &&
				DEBIAN_FRONTEND=noninteractive apt-get install -y -q btrfs-progs >/dev/null 2>&1
		} || die "apt-get could not install btrfs-progs; install it yourself and rerun"
	elif command -v dnf >/dev/null 2>&1; then
		echo "kt install: installing btrfs-progs with dnf (the worker needs the btrfs tool)"
		dnf install -y -q btrfs-progs >/dev/null 2>&1 ||
			die "dnf could not install btrfs-progs; install it yourself and rerun"
	fi
	hash -r 2>/dev/null || true
}

# ufw drops DNS queries from instances to the bridge, forwarded instance
# traffic (on hosts without Docker's DOCKER-USER accepts), and IP-in-IP
# between workers on different subnets. Allow those, and the API port on a
# master; Kontiner's own nftables tables still decide which instances may
# talk to each other, so IP-in-IP is accepted here from any source.
setup_firewall() {
	[ -z "$no_firewall" ] || return 0
	if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q '^Status: active'; then
		echo "kt install: ufw is active; allowing Kontiner traffic (pass --no-firewall to manage it yourself)"
		[ "$mode" != master ] || ufw_rule allow "$port/tcp" comment 'Kontiner API'
		ufw_rule allow in on kontiner0 to any port 53 comment 'Kontiner instance DNS'
		ufw_rule route allow in on kontiner0 comment 'Kontiner instance traffic'
		ufw_rule route allow out on kontiner0 comment 'Kontiner instance traffic'
		[ -z "$open_nodeports" ] || ufw_rule allow 30000:32767/tcp comment 'Kontiner NodePorts'
		ufw_ipip
	elif command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
		echo "kt install: warning: firewalld is running and was left as it is; allow instance DNS (port 53 from 10.88.0.0/16), forwarding on kontiner0, IP protocol 4 from other workers${port:+, and $port/tcp for the API}" >&2
	fi
}

ufw_rule() {
	out=$(ufw "$@" 2>&1) || die "ufw $* failed: $out"
	case $out in *Skipping*) ;; *) echo "kt install: ufw $*" ;; esac
}

# IP-in-IP is IP protocol 4, which the ufw command line cannot express.
ufw_ipip() {
	[ -f "$ufw_before" ] || die "$ufw_before is missing; pass --no-firewall to manage ufw yourself"
	grep -Eq '^[[:space:]]*-A ufw-before-input -p (4|ipencap)( |$)' "$ufw_before" && return 0
	awk '
		/^\*filter/ { filter = 1 }
		filter && /^COMMIT/ && !done {
			print "# Kontiner: IP-in-IP (protocol 4) between workers on different subnets"
			print "-A ufw-before-input -p 4 -j ACCEPT"
			done = 1
		}
		{ print }
		END { exit !done }' "$ufw_before" > "$work/before.rules" || die "no *filter COMMIT line in $ufw_before"
	cp -p "$ufw_before" "$ufw_before.kontiner.bak"
	cat "$work/before.rules" > "$ufw_before"
	out=$(ufw reload 2>&1) || die "ufw reload failed: $out"
	echo "kt install: added IP-in-IP to $ufw_before (previous copy: $ufw_before.kontiner.bak)"
}

safe_dir() {
	case $1 in
	/ | *[!A-Za-z0-9_./-]* | *//* | */./* | */. | */../* | */..) return 1 ;;
	/*) return 0 ;;
	*) return 1 ;;
	esac
}

# Give the user who ran sudo a copy of the admin credentials and a "master"
# context in their own ~/.kontiner, so kt works for them without sudo. Files
# are written as that user, never by root inside their home.
user_context() {
	user=${SUDO_USER:-}
	[ -n "$user" ] && [ "$user" != root ] || return 1
	home=$(getent passwd "$user" | cut -d: -f6)
	[ -n "$home" ] && [ -d "$home" ] || return 1
	creds=$home/.kontiner/credentials/master
	runuser -u "$user" -- mkdir -p "$creds" && runuser -u "$user" -- chmod 0700 "$home/.kontiner" "$home/.kontiner/credentials" "$creds" || return 1
	for f in ca.crt client.crt client.key; do
		# shellcheck disable=SC2016
		runuser -u "$user" -- sh -c 'umask 077 && cat > "$1.tmp" && mv -f "$1.tmp" "$1"' sh "$creds/$f" < "$admin_dir/$f" || return 1
	done
	runuser -u "$user" -- env -u KONTINER_CONFIG HOME="$home" "$target" context add master \
		--server "https://$address:$port" --credentials "$creds" --use >/dev/null || return 1
	echo "kt install: added context master for $user (credentials in $creds); run kt get nodes"
}

read_join_token() (
	[ -t 2 ] || exit 1
	mode_before=$(stty -g </dev/tty) || exit 1
	trap 'stty "$mode_before" </dev/tty; printf "\n" >&2' EXIT
	trap 'exit 130' INT TERM HUP
	printf 'Kontiner enrollment token: ' >&2
	stty -echo </dev/tty || exit 1
	IFS= read -r entered </dev/tty || exit 1
	[ -n "$entered" ] || exit 1
	printf '%s\n' "$entered"
)

if [ "$mode" = master ]; then
	[ -z "$server$fingerprint$node_name$credentials" ] || die "--server, --ca-sha256, --name, and --credentials are not master options"
	# An installed master keeps its address, unless that address is no longer
	# on this host (a laptop on another network): then it moves to a new one,
	# given with --address or chosen like a new install's. A new master
	# defaults to this host's private IPv4.
	existing_listen=$(setting "$config_dir/master.env" KONTINER_MASTER_LISTEN)
	old_address=${existing_listen%:*}
	moved_from=
	if [ -n "$old_address" ] && ! local_ipv4 "$old_address"; then
		moved_from=$old_address
		echo "kt install: the master address $old_address is no longer on this host" >&2
		if [ -z "$address" ]; then
			terminal || die "the master address $old_address is no longer on this host; pass --address with the IPv4 workers reach now"
			choose_master_address
		fi
		[ "$address" != "$old_address" ] || die "--address $address is not on this host"
		echo "kt install: moving the master from $old_address to $address"
	fi
	if [ -z "$address" ]; then
		address=$old_address
	fi
	if [ -z "$address" ]; then
		choose_master_address
	fi
	ipv4 "$address" || die "--address must be an IPv4 address"
	case $advertise in *[!A-Za-z0-9.,-]* | ,* | *, | *,,*) die "--advertise takes comma-separated DNS names or IPs" ;; esac
	advertise_list=$address
	if [ -n "$moved_from" ]; then
		# Keep the extra certificate names; the old address is dropped.
		old_ifs=$IFS
		IFS=,
		for name in $(setting "$config_dir/master.env" KONTINER_MASTER_ADVERTISE); do
			case ",$moved_from,$advertise_list," in *",$name,"*) ;; *) advertise_list=$advertise_list,$name ;; esac
		done
		IFS=$old_ifs
	fi
	old_ifs=$IFS
	IFS=,
	for name in $advertise; do
		case ",$advertise_list," in *",$name,"*) ;; *) advertise_list=$advertise_list,$name ;; esac
	done
	IFS=$old_ifs
	[ "$address" != 0.0.0.0 ] || die "--address must identify this master host"
	for tool in getent useradd runuser; do command -v "$tool" >/dev/null 2>&1 || die "$tool is required for master setup"; done
	master_dir=$(setting "$config_dir/master.env" KONTINER_MASTER_DATA_DIR)
	master_dir=${master_dir:-/var/lib/kontiner-master}
	safe_dir "$master_dir" || die "unsupported master data directory in $config_dir/master.env"
	# New installs listen on 9433; an existing master keeps the port it has.
	port=9433
	if [ -e "$config_dir/master.env" ]; then
		existing_listen=$(setting "$config_dir/master.env" KONTINER_MASTER_LISTEN)
		case $existing_listen in
		"$address":[0-9]*) port=${existing_listen#"$address":} ;;
		"$moved_from":[0-9]*) port=${existing_listen#"$moved_from":} ;;
		*) die "existing master listen setting differs; keep its address or update $config_dir/master.env first" ;;
		esac
		case $port in *[!0-9]*) die "unsupported master listen port in $config_dir/master.env" ;; esac
	fi
	worker_env=$config_dir/master-worker.env
	worker_key=KONTINER_SYSTEM_WORKER_DATA_DIR
	default_worker_dir=/var/lib/kontiner-system-worker
	service=kontiner-control-plane.target
	units='kontiner-master.service kontiner-master-worker.service kontiner-control-plane.target'
	opposite=kontiner-worker.service
elif [ "$mode" = worker ]; then
	[ -z "$address" ] || die "--address is a master option"
	worker_env=$config_dir/worker.env
	worker_key=KONTINER_WORKER_DATA_DIR
	default_worker_dir=/var/lib/kontiner
	service=kontiner-worker.service
	units=$service
	opposite=kontiner-master-worker.service
fi

if [ "$mode" != cli ]; then
	configured_dir=$(setting "$worker_env" "$worker_key")
	if [ -e "$worker_env" ] && [ -n "$worker_dir" ] && [ "$worker_dir" != "${configured_dir:-$default_worker_dir}" ]; then
		die "existing worker data directory differs; update $worker_env first"
	fi
	worker_dir=${worker_dir:-${configured_dir:-$default_worker_dir}}
	safe_dir "$worker_dir" || die "use an absolute worker data directory without spaces or special characters"
	if [ "$mode" = master ] && [ "${worker_dir%/}" = "${master_dir%/}" ]; then
		die "master and system worker must use separate data directories"
	fi
	[ -z "$btrfs_image" ] || [ -z "$no_btrfs_image" ] || die "choose --btrfs-image or --no-btrfs-image"
	[ -z "$no_firewall" ] || [ -z "$open_nodeports" ] || die "choose --no-firewall or --open-nodeports"
	if [ -z "$no_btrfs_image" ]; then
		btrfs_image=${btrfs_image:-30G}
		printf '%s\n' "$btrfs_image" | grep -Eq '^[1-9][0-9]*[MGT]$' || die "--btrfs-image needs a size such as 512M, 30G, or 1T"
	fi
	if systemctl is-active --quiet "$opposite" || systemctl is-enabled --quiet "$opposite"; then
		die "$opposite already manages a worker on this host"
	fi
	if [ "$mode" = worker ] && [ ! -s "$worker_dir/cluster.json" ]; then
		[ -n "$server" ] && [ -n "$fingerprint" ] || die "first worker setup needs --server and --ca-sha256"
		[ -n "${KONTINER_JOIN_TOKEN:-}" ] || [ -t 2 ] || die "provide KONTINER_JOIN_TOKEN when installing without a terminal"
	fi
fi

# The same rule as scripts/dist.sh: vMAJOR.MINOR.PATCH[-prerelease].
is_tag() { printf '%s\n' "$1" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$'; }
if [ "$version" != latest ]; then
	case $version in v*) ;; *) version=v$version ;; esac
	is_tag "$version" || die "version $version is not vMAJOR.MINOR.PATCH[-prerelease] or latest"
fi
case $releases in https://*) ;; *) die "KONTINER_RELEASES_URL must be an https:// URL" ;; esac

[ "$(uname -s)" = Linux ] || die "only Linux is supported (this is $(uname -s))"
case $(uname -m) in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture $(uname -m) (supported: x86_64/amd64, aarch64/arm64)" ;;
esac

target=$bin_dir/kt
if [ -d "$target" ]; then
	die "$target is a directory; remove it or choose another --bin-dir"
fi

# Clean up from the first temporary file on.
tmp=
work=
trap 'rm -f "$tmp"; [ -z "$work" ] || rm -rf "$work"' EXIT
trap 'exit 130' INT TERM
work=$(mktemp -d "${TMPDIR:-/tmp}/kt-install.XXXXXX") || die "cannot create a temporary directory"

# Transport policy, identical for both tools: HTTPS only (redirects too),
# TLS 1.2 or later, 3 retries. fetch URL FILE; final_url URL prints the URL
# after redirects.
if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 -o "$2" "$1"; }
	final_url() { curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 -o /dev/null -w '%{url_effective}' "$1"; }
elif command -v wget >/dev/null 2>&1; then
	# wget has no redirect protocol filter: refuse the result when any hop
	# (as logged with -S) left HTTPS. Nothing fetched that way is used.
	wget_https() { # LOG URL [wget args...]
		log=$1 url=$2
		shift 2
		wget -S --https-only --secure-protocol=TLSv1_2 --tries=3 "$@" "$url" 2> "$log" || { cat "$log" >&2; return 1; }
		if grep -Ei '^ *location: *http://' "$log" >/dev/null; then
			echo "kt install: $url redirected to plain HTTP" >&2
			return 1
		fi
	}
	fetch() { wget_https "$work/wget.log" "$1" -q -O "$2"; }
	final_url() {
		wget_https "$work/wget.log" "$1" -q -O /dev/null || return 1
		awk -v u="$1" 'tolower($1) == "location:" { u = $2 } END { print u }' "$work/wget.log" | tr -d '\r'
	}
else
	die "curl or wget is required"
fi
if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum "$1" | cut -d' ' -f1; }
elif command -v shasum >/dev/null 2>&1; then
	sha256() { shasum -a 256 "$1" | cut -d' ' -f1; }
else
	die "sha256sum or shasum is required"
fi

# Resolve "latest" once, so every file comes from the same tag.
if [ "$version" = latest ]; then
	url=$(final_url "$releases/latest") || die "cannot resolve the latest release at $releases/latest"
	version=${url##*/}
	is_tag "$version" || die "the latest release resolved to '$version', not a release tag"
	echo "kt install: latest release is $version"
fi
base=$releases/download/$version

asset=kt-linux-$arch
if [ -n "$use_sudo" ]; then
	# Root only puts the verified file in place.
	tmp=$work/kt
else
	mkdir -p "$bin_dir" || die "cannot create $bin_dir"
	# Download next to the target so the final rename is atomic.
	tmp=$(mktemp "$bin_dir/.kt.XXXXXX") || die "cannot write to $bin_dir"
fi

echo "kt install: downloading $asset ($version) from $base"
fetch "$base/SHA256SUMS" "$work/SHA256SUMS" || die "cannot download $base/SHA256SUMS"
fetch_verified() {
	fetch "$base/$1" "$2" || die "cannot download $base/$1"
	want=$(awk -v f="$1" '$2 == f || $2 == "*" f { print $1 }' "$work/SHA256SUMS")
	[ -n "$want" ] || die "SHA256SUMS has no entry for $1"
	got=$(sha256 "$2")
	[ "$got" = "$want" ] || die "checksum mismatch for $1: expected $want, got $got; nothing was installed"
}
fetch_verified "$asset" "$tmp"

chmod 0755 "$tmp"
new=$("$tmp" version 2>/dev/null) || die "the downloaded binary does not run on this host; nothing was installed"
[ "v$new" = "$version" ] || die "the downloaded binary reports version $new, expected ${version#v}; nothing was installed"

if [ "$mode" != cli ]; then
	for unit in $units; do fetch_verified "$unit" "$work/$unit"; done
	mkdir -p "$worker_dir"
	if [ -n "$btrfs_image" ] && ! on_btrfs "$worker_dir"; then provision_btrfs_image; fi
	command -v btrfs >/dev/null 2>&1 || install_btrfs_progs
	setup_firewall
	if ! "$tmp" worker preflight --data-dir "$worker_dir"; then
		on_btrfs "$worker_dir" || [ -z "$no_btrfs_image" ] ||
			echo "kt install: rerun without --no-btrfs-image to back $worker_dir with a 30G Btrfs image file" >&2
		die "worker preflight failed; resolve the findings before installing services"
	fi
	if [ "$mode" = worker ]; then
		if [ -s "$worker_dir/cluster.json" ]; then
			echo 'kt install: using the existing worker identity and master URL'
		else
			if [ -z "${KONTINER_JOIN_TOKEN:-}" ]; then
				KONTINER_JOIN_TOKEN=$(read_join_token) || die "could not read the enrollment token"
			fi
			export KONTINER_JOIN_TOKEN
			set -- node join --data-dir "$worker_dir" --server "$server" --ca-sha256 "$fingerprint"
			[ -z "$node_name" ] || set -- "$@" --name "$node_name"
			"$tmp" "$@" || die "worker join failed; check the URL, CA fingerprint, and enrollment token"
		fi
		unset KONTINER_JOIN_TOKEN
	fi
fi

old=
if [ -d "$target" ]; then
	die "$target is a directory; nothing was installed"
elif [ -x "$target" ]; then
	old=$("$target" version 2>/dev/null || echo unknown)
fi
if [ -n "$use_sudo" ]; then
	echo "kt install: installing to $bin_dir with sudo"
	# shellcheck disable=SC2016 # expanded by the inner shell
	sudo sh -c 'mkdir -p "$2" && { cp "$1" "$2/.kt.new" && chmod 0755 "$2/.kt.new" && mv -f "$2/.kt.new" "$2/kt" || { rm -f "$2/.kt.new"; exit 1; }; }' sh "$tmp" "$bin_dir" ||
		die "could not install to $bin_dir with sudo; nothing was installed (to install without root, pass --bin-dir DIR)"
else
	mv -f "$tmp" "$target"
fi
tmp=

if [ -n "$old" ]; then
	echo "kt install: upgraded $target from $old to $new"
else
	echo "kt install: installed kt $new to $target"
fi
case ":$PATH:" in
*":$bin_dir:"*) ;;
*) echo "kt install: add $bin_dir to PATH, e.g. echo 'export PATH=\"$bin_dir:\$PATH\"' >> ~/.profile" ;;
esac

first=$(command -v kt || true)
case $first in
/*) [ "$first" -ef "$target" ] || echo "kt install: note: $first is another kt that your shell finds first; remove it to use $target" ;;
esac

if [ "$mode" = cli ] && [ -n "$server" ]; then
	"$target" context add master --server "$server" --credentials "$credentials" --use >/dev/null ||
		die "kt is installed, but adding the context failed; check --server and --credentials"
	echo "kt install: added context master for $server (credentials in $credentials); run kt get nodes"
fi

if [ "$mode" != cli ]; then
	mkdir -p "$config_dir" "$unit_dir"
	for unit in $units; do install -m 0644 "$work/$unit" "$unit_dir/$unit"; done
	if [ "$mode" = master ]; then
		worker_unit=kontiner-master-worker.service
		getent passwd kontiner-master >/dev/null || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin kontiner-master
		if [ ! -e "$config_dir/master.env" ]; then
			printf 'KONTINER_MASTER_LISTEN=%s:%s\nKONTINER_MASTER_ADVERTISE=%s\n' "$address" "$port" "$advertise_list" > "$work/master.env"
			install -m 0644 "$work/master.env" "$config_dir/master.env"
		else
			# A new address or names: the master issues a matching certificate
			# when it restarts.
			[ -z "$moved_from" ] || set_setting "$config_dir/master.env" KONTINER_MASTER_LISTEN "$address:$port"
			[ -z "$moved_from$advertise" ] || set_setting "$config_dir/master.env" KONTINER_MASTER_ADVERTISE "$advertise_list"
		fi
		advertise_list=$(setting "$config_dir/master.env" KONTINER_MASTER_ADVERTISE)
		if [ ! -e "$worker_env" ]; then
			printf '%s=%s\nKONTINER_SYSTEM_WORKER_SERVER=https://%s:%s\nKONTINER_SYSTEM_WORKER_ADVERTISE=%s\n' \
				"$worker_key" "$worker_dir" "$address" "$port" "$address" > "$work/worker.env"
			install -m 0644 "$work/worker.env" "$worker_env"
		elif [ -n "$moved_from" ]; then
			# The system worker follows the master to its new address.
			[ "$(setting "$worker_env" KONTINER_SYSTEM_WORKER_SERVER)" != "https://$moved_from:$port" ] ||
				set_setting "$worker_env" KONTINER_SYSTEM_WORKER_SERVER "https://$address:$port"
			[ "$(setting "$worker_env" KONTINER_SYSTEM_WORKER_ADVERTISE)" != "$moved_from" ] ||
				set_setting "$worker_env" KONTINER_SYSTEM_WORKER_ADVERTISE "$address"
		fi
	else
		worker_unit=kontiner-worker.service
		if [ ! -e "$worker_env" ]; then
			printf '%s=%s\n' "$worker_key" "$worker_dir" > "$work/worker.env"
			install -m 0644 "$work/worker.env" "$worker_env"
		fi
	fi
	if [ "$worker_dir" != "$default_worker_dir" ]; then
		printf '[Unit]\nRequiresMountsFor=\nRequiresMountsFor=%s\n' "$worker_dir" > "$work/20-kontiner-data-dir.conf"
		mkdir -p "$unit_dir/$worker_unit.d"
		install -m 0644 "$work/20-kontiner-data-dir.conf" "$unit_dir/$worker_unit.d/"
	else
		rm -f "$unit_dir/$worker_unit.d/20-kontiner-data-dir.conf"
	fi
	systemctl daemon-reload
	systemctl enable "$service"
	systemctl restart "$service"
	if [ "$mode" = master ]; then
		systemctl is-active --quiet kontiner-master.service || die "master did not start; check journalctl -u kontiner-master"
		systemctl is-active --quiet kontiner-master-worker.service || die "system worker did not start; check journalctl -u kontiner-master-worker"
		admin_dir=$config_dir/admin
		if [ ! -s "$admin_dir/client.key" ] || [ ! -s "$admin_dir/client.crt" ] || [ ! -s "$admin_dir/ca.crt" ]; then
			"$target" master user create admin --role operator --data-dir "$master_dir" --out "$admin_dir"
		fi
		KONTINER_CONFIG="$config_dir/admin-context.json" "$target" context add master \
			--server "https://$address:$port" --credentials "$admin_dir" --use >/dev/null
		KONTINER_CONFIG="$config_dir/admin-context.json" "$target" get nodes >/dev/null
		kt_cmd="sudo env KONTINER_CONFIG=$config_dir/admin-context.json kt"
		if user_context; then kt_cmd=kt; fi
		join=$(runuser -u kontiner-master -- "$target" node token create --ttl 1h --data-dir "$master_dir")
		token=$(printf '%s\n' "$join" | awk '/^enrollment token/ { print $NF; exit }')
		ca_fp=$(printf '%s\n' "$join" | awk '/^cluster CA:/ { print $3; exit }')
		[ -n "$token" ] && [ -n "$ca_fp" ] || die "could not create a worker enrollment token"
		api=https://$address:$port
		# Workers must not be newer than the master: pin this release.
		worker_cmd="curl -fsSL --proto '=https' --proto-redir '=https' $base/install.sh | sudo env KONTINER_JOIN_TOKEN=$token sh -s -- worker --server $api --ca-sha256 $ca_fp --version $version"
		[ -z "$moved_from" ] || echo "kt install: workers on other hosts still use https://$moved_from:$port: set \"server\" to $api in cluster.json in their data directory, then restart kontiner-worker" >&2
		cat <<READY

Kontiner master $new is ready.
  API          $api (certificate names: $advertise_list)
  Nodes        $kt_cmd get nodes
  CA           $ca_fp

Add a worker node: run this on the worker host. Its data goes to /var/lib/kontiner
(a 30G Btrfs image is made there if it is not on Btrfs). The token works once,
for 1 hour.

  $worker_cmd

  More workers: sudo -u kontiner-master kt node token create --ttl 1h --data-dir $master_dir
  then run the same command with the new token. Add --name NODE to pick a node name
  (default: the worker's hostname).

Use kt from another machine: create credentials here, copy the directory there,
then install the CLI with them:

  sudo kt master user create NAME --role operator --data-dir $master_dir --out ./NAME && sudo chown -R "\$USER" ./NAME
  curl -fsSL --proto '=https' --proto-redir '=https' $base/install.sh | sh -s -- --version $version --server $api --credentials ./NAME
READY
	else
		systemctl is-active --quiet kontiner-worker.service || die "worker did not start; check journalctl -u kontiner-worker"
	fi
fi
