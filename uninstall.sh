#!/bin/sh
# Remove Kontiner services installed by install.sh (master and/or worker).
#
#   curl -fsSL https://github.com/savana-id/kontiner/releases/latest/download/uninstall.sh | sudo sh -s --
#   sudo sh uninstall.sh --purge --yes
#
# Default: stop and disable the services, stop leftover containers, remove the
# instance network (bridge kontiner0, nft tables), the systemd units, and
# /usr/local/bin/kt. Data and /etc/kontiner stay, so install.sh can reinstall
# with the same cluster CA, etcd data, worker identity, and volumes.
#
# --purge also deletes, after a confirmation (or --yes): the master, system
# worker, and worker data directories named in /etc/kontiner (volumes
# included), Btrfs images created by install.sh --btrfs-image with their fstab
# entries, /etc/kontiner, and the kontiner-master user. This cannot be undone.
#
# Drain a worker (kt node drain NODE) before uninstalling it from a cluster.
set -eu

config_dir=/etc/kontiner
unit_dir=/etc/systemd/system
fstab=/etc/fstab
bin=/usr/local/bin/kt
cgroup_root=/sys/fs/cgroup
purge= yes=

die() { echo "kt uninstall: $*" >&2; exit 1; }
say() { echo "kt uninstall: $*"; }
usage() {
	cat <<'USAGE'
Usage: uninstall.sh [--purge] [--yes]
  (default)  stop services and containers; remove units, network, and kt; keep data
  --purge    also delete data directories, volumes, Btrfs images, /etc/kontiner,
             and the kontiner-master user (asks first)
  --yes      do not ask before purging (needed without a terminal)
USAGE
}

while [ $# -gt 0 ]; do
	case $1 in
	--purge) purge=1; shift ;;
	--yes | -y) yes=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*) die "unknown option $1" ;;
	esac
done

[ "$(id -u)" = 0 ] || die "run as root (for example: sudo sh uninstall.sh)"
command -v systemctl >/dev/null 2>&1 || die "systemctl is required"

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

# Directories this script may delete: absolute, plain, and never a system path.
safe_dir() {
	case $1 in
	/ | *[!A-Za-z0-9_./-]* | *//* | */./* | */. | */../* | */..) return 1 ;;
	/bin | /boot | /dev | /etc | /home | /lib | /lib64 | /mnt | /opt | /proc | /root | /run | /sbin | /srv | /sys | /tmp | /usr | /var | /var/lib) return 1 ;;
	/*) return 0 ;;
	*) return 1 ;;
	esac
}

master_dir=$(setting "$config_dir/master.env" KONTINER_MASTER_DATA_DIR)
master_dir=${master_dir:-/var/lib/kontiner-master}
system_worker_dir=$(setting "$config_dir/master-worker.env" KONTINER_SYSTEM_WORKER_DATA_DIR)
system_worker_dir=${system_worker_dir:-/var/lib/kontiner-system-worker}
worker_dir=$(setting "$config_dir/worker.env" KONTINER_WORKER_DATA_DIR)
worker_dir=${worker_dir:-/var/lib/kontiner}
for dir in "$master_dir" "$system_worker_dir" "$worker_dir"; do
	safe_dir "$dir" || die "refusing unsupported data directory '$dir' from $config_dir"
done

if [ -n "$purge" ] && [ -z "$yes" ]; then
	[ -t 0 ] || [ -t 2 ] || die "--purge deletes all Kontiner data; rerun with --yes to confirm without a terminal"
	{
		echo "This permanently deletes Kontiner data, including every volume:"
		for dir in "$master_dir" "$system_worker_dir" "$worker_dir"; do
			[ ! -e "$dir" ] || echo "  $dir"
		done
		echo "  $config_dir (cluster CA, admin credentials, settings)"
		printf 'Type "purge" to continue: '
	} >&2
	IFS= read -r answer </dev/tty || answer=
	[ "$answer" = purge ] || die "nothing was purged"
fi

# 1. Services. Containers run in their own cgroups and outlive the service.
units='kontiner-backup.timer kontiner-backup.service kontiner-control-plane.target kontiner-master-worker.service kontiner-worker.service kontiner-master.service'
for unit in $units; do
	if systemctl is-enabled --quiet "$unit" 2>/dev/null || systemctl is-active --quiet "$unit" 2>/dev/null; then
		say "stopping $unit"
		systemctl disable --now "$unit" >/dev/null 2>&1 || systemctl stop "$unit" || true
	fi
done

# 2. Leftover containers, then their now-empty cgroups.
if command -v runc >/dev/null 2>&1; then
	for dir in "$system_worker_dir" "$worker_dir"; do
		for root in "$dir/runc" "$dir/bootstrap/runc"; do
			[ -d "$root" ] || continue
			for id in $(runc --root "$root" list -q 2>/dev/null); do
				say "removing container $id"
				runc --root "$root" delete --force "$id" || echo "kt uninstall: could not remove container $id" >&2
			done
		done
	done
fi
for parent in kontiner kontiner-bootstrap; do
	[ -d "$cgroup_root/$parent" ] || continue
	find "$cgroup_root/$parent" -depth -type d -exec rmdir {} \; 2>/dev/null || true
	[ ! -d "$cgroup_root/$parent" ] || echo "kt uninstall: $cgroup_root/$parent still has processes" >&2
done

# 3. Instance network: the bridge and the nft tables the worker installed.
if command -v nft >/dev/null 2>&1; then
	for table in "inet kontiner" "bridge kontiner" "inet kontiner_ct" "inet kontiner_nat"; do
		# shellcheck disable=SC2086 # family and name are two arguments
		if nft list table $table >/dev/null 2>&1; then
			nft delete table $table && say "removed nft table $table"
		fi
	done
fi
if command -v ip >/dev/null 2>&1 && ip link show kontiner0 >/dev/null 2>&1; then
	ip link delete kontiner0 && say "removed bridge kontiner0"
fi

# 4. Units, drop-ins, and the binary.
for unit in $units; do
	rm -f "$unit_dir/$unit"
	rm -f "$unit_dir/$unit.d/20-kontiner-data-dir.conf"
	rmdir "$unit_dir/$unit.d" 2>/dev/null || true
done
systemctl daemon-reload
systemctl reset-failed $units >/dev/null 2>&1 || true
# On purge, drop the "master" context install.sh added for the user who ran
# sudo, while kt is still here to do it (as that user, in their own config).
user=${SUDO_USER:-} user_home= user_creds=
if [ -n "$purge" ] && [ -n "$user" ] && [ "$user" != root ] && command -v getent >/dev/null 2>&1; then
	user_home=$(getent passwd "$user" | cut -d: -f6)
	[ -z "$user_home" ] || user_creds=$user_home/.kontiner/credentials/master
	if [ -n "$user_creds" ] && [ -x "$bin" ] && [ -f "$user_home/.kontiner/config.json" ] &&
		grep -q "$user_creds" "$user_home/.kontiner/config.json" 2>/dev/null; then
		runuser -u "$user" -- env -u KONTINER_CONFIG HOME="$user_home" "$bin" context remove master >/dev/null 2>&1 &&
			say "removed context master for $user" || true
	fi
fi
if [ -e "$bin" ]; then
	rm -f "$bin"
	say "removed $bin"
fi

if [ -z "$purge" ]; then
	say "services removed; data kept in $master_dir, $system_worker_dir, $worker_dir and $config_dir"
	say "rerun with --purge to delete them"
	exit 0
fi

# 5. Data. A Btrfs image made by install.sh --btrfs-image is unmounted and
#    deleted with its fstab entry; other filesystems keep their mount point.
purge_dir() {
	dir=$1
	image=$dir.img
	if [ -f "$fstab" ] && awk -v img="$image" -v dir="$dir" '$1 == img && $2 == dir && $3 == "btrfs" { found=1 } END { exit !found }' "$fstab"; then
		if mountpoint -q "$dir" 2>/dev/null; then
			umount "$dir" || die "cannot unmount $dir; stop what uses it and rerun"
		fi
		awk -v img="$image" -v dir="$dir" '!($1 == img && $2 == dir)' "$fstab" > "$fstab.kontiner.tmp" &&
			cat "$fstab.kontiner.tmp" > "$fstab" && rm -f "$fstab.kontiner.tmp" || die "cannot update $fstab"
		rm -f "$image"
		rmdir "$dir" 2>/dev/null || true
		say "removed Btrfs image $image and its $fstab entry"
	fi
	[ -d "$dir" ] || return 0
	# Volumes are Btrfs subvolumes: delete them deepest first.
	if command -v btrfs >/dev/null 2>&1; then
		btrfs subvolume list -o "$dir" >/dev/null 2>&1 &&
			find "$dir" -mindepth 1 -depth -type d -inum 256 -exec btrfs subvolume delete {} \; >/dev/null 2>&1 || true
	fi
	if mountpoint -q "$dir" 2>/dev/null; then
		find "$dir" -mindepth 1 -maxdepth 1 -exec rm -rf {} + || die "cannot delete the contents of $dir"
		say "emptied $dir (left mounted)"
	else
		rm -rf "$dir" || die "cannot delete $dir"
		say "removed $dir"
	fi
}
for dir in "$system_worker_dir" "$worker_dir" "$master_dir"; do purge_dir "$dir"; done

# The credentials install.sh copied for the user who ran sudo.
if [ -n "$user_creds" ]; then
	creds=$user_creds
	if [ -d "$creds" ] && [ ! -L "$creds" ]; then
		rm -rf "$creds"
		say "removed $creds"
	fi
fi

rm -rf "$config_dir"
say "removed $config_dir"
if command -v getent >/dev/null 2>&1 && getent passwd kontiner-master >/dev/null 2>&1; then
	userdel kontiner-master 2>/dev/null && say "removed user kontiner-master" || true
	getent group kontiner-master >/dev/null 2>&1 && groupdel kontiner-master 2>/dev/null || true
fi
say "Kontiner removed from this host"
