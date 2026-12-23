#!/bin/sh
# Offline acceptance test for install.sh. Release artifacts built by
# scripts/dist.sh are served over HTTPS by scripts/fake-releases.py, laid out
# like GitHub Releases (latest redirect, asset redirect). No GitHub login.
# Every case runs once with curl and once with wget, each from a PATH that
# holds only the tools install.sh may use.
#
# Usage: scripts/test-install.sh [SHELL] [PORT]   (default: sh 18471; e.g. dash, bash)
set -eu

sh_bin=${1:-sh}
port=${2:-18471}
http_port=$((port + 1))
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
srv=
trap '[ -z "$srv" ] || kill "$srv" 2>/dev/null; chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok   $*"; }

case $(uname -m) in
x86_64 | amd64) host=amd64 other=arm64 other_m=aarch64 ;;
aarch64 | arm64) host=arm64 other=amd64 other_m=x86_64 ;;
*) fail "unsupported test host $(uname -m)" ;;
esac

# Releases: two good ones and three broken ones.
cd "$root"
rel=$work/releases
scripts/dist.sh v0.4.0 "$rel/v0.4.0" >/dev/null
scripts/dist.sh v0.5.0 "$rel/v0.5.0" >/dev/null
cp -r "$rel/v0.5.0" "$rel/v0.5.1-tampered"
printf 'tampered' >> "$rel/v0.5.1-tampered/kt-linux-$host"
cp -r "$rel/v0.5.0" "$rel/v0.5.2-nosum"
grep -v "kt-linux-$host\$" "$rel/v0.5.0/SHA256SUMS" > "$rel/v0.5.2-nosum/SHA256SUMS"
cp -r "$rel/v0.4.0" "$rel/v0.5.3-mislabeled"

# A throwaway CA and server certificate for 127.0.0.1.
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj /CN=test-ca \
	-keyout "$work/ca.key" -out "$work/ca.pem" 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj /CN=127.0.0.1 \
	-keyout "$work/srv.key" -out "$work/srv.csr" 2>/dev/null
printf 'subjectAltName=IP:127.0.0.1\n' > "$work/ext"
openssl x509 -req -in "$work/srv.csr" -CA "$work/ca.pem" -CAkey "$work/ca.key" -CAcreateserial -days 1 \
	-extfile "$work/ext" -out "$work/srv.pem" 2>/dev/null
echo v0.5.0 > "$rel/latest"
python3 -I scripts/fake-releases.py "$rel" "$port" "$http_port" "$work/srv.pem" "$work/srv.key" > "$work/srv.log" 2>&1 &
srv=$!
for _ in $(seq 1 50); do grep -q ready "$work/srv.log" && break; sleep 0.1; done
grep -q ready "$work/srv.log" || fail "fake releases server: $(cat "$work/srv.log")"

# Minimal PATHs: what install.sh needs, plus curl or wget.
mkbin() { # dir tool...
	d=$1
	shift
	mkdir -p "$d"
	for t in sh dash bash uname mktemp mkdir rm grep awk cut tr cat chmod mv cp id sha256sum "$@"; do
		p=$(command -v "$t") && ln -sf "$p" "$d/$t"
	done
}
mkbin "$work/bin-curl" curl
mkbin "$work/bin-wget" wget
printf 'ca_certificate = %s\n' "$work/ca.pem" > "$work/wgetrc"

# Never use GitHub credentials, even if the runner has them.
unset GH_TOKEN GITHUB_TOKEN 2>/dev/null || true
releases=https://127.0.0.1:$port/r/releases

for tool in curl wget; do
	export HOME="$work/home-$tool"
	mkdir -p "$HOME"
	bin_dir=$HOME/system/bin
	bin=$bin_dir/kt
	path=$work/bin-$tool
	mkdir -p "$bin_dir"
	install() { # [env assignments] -- args
		# The system paths are relocated in the test copy only.
		sed "s|/usr/local/bin|$bin_dir|g; s|^unit_dir=/etc/systemd/system$|unit_dir=$HOME/units|" "$root/install.sh" > "$HOME/install.sh"
		env PATH="$path" HOME="$HOME" CURL_CA_BUNDLE="$work/ca.pem" WGETRC="$work/wgetrc" \
			KONTINER_RELEASES_URL="${RELEASES:-$releases}" "$sh_bin" "$HOME/install.sh" "$@"
	}

	# 1. Clean install of "latest" into the default directory. The server
	#    moves "latest" after the first request: one resolution must serve
	#    both the binary and SHA256SUMS.
	printf 'v0.5.0\nv0.4.0\n' > "$rel/latest"
	: > "$rel/requests.log"
	out=$(install 2>&1) || fail "$tool clean install: $out"
	[ -x "$bin" ] || fail "$tool clean install: $bin missing"
	[ "$("$bin" version)" = 0.5.0 ] || fail "$tool kt version = $("$bin" version)"
	echo "$out" | grep -q "latest release is v0.5.0" || fail "$tool latest message: $out"
	echo "$out" | grep -q "installed kt 0.5.0" || fail "$tool clean install message: $out"
	echo "$out" | grep -q "add $bin_dir to PATH" || fail "$tool PATH hint missing: $out"
	[ "$(grep -c '/latest$' "$rel/requests.log")" = 1 ] || fail "$tool resolved latest more than once: $(cat "$rel/requests.log")"
	! grep -q '/download/v0.4.0/' "$rel/requests.log" || fail "$tool mixed tags: $(cat "$rel/requests.log")"
	[ -z "$(find "$bin_dir" -name '.kt.*')" ] || fail "$tool temp file left behind"
	pass "$tool: clean install of latest (resolved once to v0.5.0), kt version = 0.5.0"

	# 2. Downgrade/upgrade between pinned versions.
	out=$(install --version v0.4.0 2>&1) || fail "$tool pinned install: $out"
	out=$(install --version 0.5.0 2>&1) || fail "$tool upgrade: $out"
	[ "$("$bin" version)" = 0.5.0 ] || fail "$tool after upgrade version = $("$bin" version)"
	echo "$out" | grep -q "upgraded .* from 0.4.0 to 0.5.0" || fail "$tool upgrade message: $out"
	pass "$tool: upgrade 0.4.0 -> 0.5.0"

	before=$(sha256sum "$bin")
	refused() { # case message args...
		name=$1 msg=$2
		shift 2
		if out=$(install "$@" 2>&1); then fail "$tool $name: installed: $out"; fi
		echo "$out" | grep -q "$msg" || fail "$tool $name: message: $out"
		[ "$(sha256sum "$bin")" = "$before" ] || fail "$tool $name: installed binary changed"
		[ -z "$(find "$bin_dir" -name '.kt.*')" ] || fail "$tool $name: temp file left"
	}
	# 3-5. Wrong checksum, missing entry, mislabeled release.
	refused "wrong checksum" "checksum mismatch" --version v0.5.1-tampered
	refused "missing entry" "no entry" --version v0.5.2-nosum
	refused "mislabeled" "reports version 0.4.0, expected 0.5.3-mislabeled" --version v0.5.3-mislabeled
	pass "$tool: wrong checksum, missing checksum entry, mislabeled release refused; binary untouched"

	# 6. Strict version syntax and HTTPS-only transport.
	for v in 1.2 v01.2.3 v1.2.3+meta "v1.2.3;rm" latest-ish; do
		refused "version $v" "is not vMAJOR.MINOR.PATCH" --version "$v"
	done
	RELEASES=http://127.0.0.1:$http_port/r/releases refused "http mirror" "must be an https:// URL" --version v0.5.0
	RELEASES=https://127.0.0.1:$port/downgrade/releases refused "redirect to http" "cannot download" --version v0.5.0
	RELEASES=https://127.0.0.1:$port/downgrade/releases refused "latest via http" "cannot resolve the latest"
	pass "$tool: bad versions, http mirror, and redirects to plain HTTP refused"

	# 7. A directory where the binary goes is refused before downloading.
	mkdir -p "$work/dirtarget/kt"
	if out=$(install --bin-dir "$work/dirtarget" 2>&1); then fail "$tool installed over a directory"; fi
	echo "$out" | grep -q "is a directory" || fail "$tool directory message: $out"
	[ -d "$work/dirtarget/kt" ] && [ -z "$(ls -A "$work/dirtarget/kt")" ] || fail "$tool directory target changed"
	rm -rf "$work/dirtarget"
	pass "$tool: directory at the target path refused"
done

# 8. Architecture selection (curl): a fake uname for the other architecture
#    picks the other asset, which cannot run here, so nothing is installed.
export HOME="$work/home-curl"
bin_dir=$HOME/system/bin
bin=$bin_dir/kt
path=$work/bin-curl
cat > "$work/fakeuname" <<FAKE
#!/bin/sh
case "\$1" in -m) echo $other_m ;; -s) echo Linux ;; esac
FAKE
chmod +x "$work/fakeuname"
ln -sf "$work/fakeuname" "$path/uname"
if out=$(install --version v0.5.0 2>&1); then
	# Hosts with binfmt/qemu can run the other architecture.
	echo "$out" | grep -q "kt-linux-$other" || fail "wrong asset chosen: $out"
else
	echo "$out" | grep -q "downloading kt-linux-$other" || fail "did not choose $other: $out"
	echo "$out" | grep -q "does not run on this host" || fail "foreign binary message: $out"
fi
printf '#!/bin/sh\ncase "$1" in -m) echo riscv64 ;; -s) echo Linux ;; esac\n' > "$work/fakeuname"
if out=$(install 2>&1); then fail "installed on riscv64"; fi
echo "$out" | grep -q "unsupported architecture riscv64" || fail "unsupported arch message: $out"
ln -sf "$(command -v uname)" "$path/uname"
[ "$("$bin" version)" = 0.5.0 ] || fail "installed binary changed after architecture failures"
pass "architecture selection ($host here, $other chosen for $other_m, riscv64 refused)"

# 9. CLI install that also adds a context for an existing master.
mkdir -p "$work/creds"
cp "$work/ca.pem" "$work/creds/ca.crt"
cp "$work/srv.pem" "$work/creds/client.crt"
cp "$work/srv.key" "$work/creds/client.key"
out=$(install --version v0.5.0 --server https://10.0.0.5:9433 --credentials "$work/creds" 2>&1) || fail "--server/--credentials: $out"
echo "$out" | grep -q 'added context master for https://10.0.0.5:9433' || fail "context message: $out"
grep -q '"current": *"master"' "$HOME/.kontiner/config.json" && grep -q "$work/creds" "$HOME/.kontiner/config.json" ||
	fail "context not saved: $(cat "$HOME/.kontiner/config.json" 2>&1)"
if out=$(install --version v0.5.0 --server https://10.0.0.5:9433 2>&1); then fail 'accepted --server alone'; fi
echo "$out" | grep -q 'go together' || fail "--server alone: $out"
if out=$(install --version v0.5.0 --server http://10.0.0.5:9433 --credentials "$work/creds" 2>&1); then fail 'accepted http server'; fi
pass 'CLI install with --server/--credentials adds and selects a master context'

# 10. Custom install directory and help.
out=$(install --version v0.5.0 --bin-dir "$work/opt/bin" 2>&1) || fail "--bin-dir: $out"
[ "$("$work/opt/bin/kt" version)" = 0.5.0 ] || fail "--bin-dir version"
"$sh_bin" "$root/install.sh" --help | grep -q "Usage: install.sh" || fail "--help"
pass "--bin-dir and --help"

# 11. Without write access to the default directory, sudo does the last step
#     only: nothing is asked for or changed when the download is bad.
if [ "$(id -u)" != 0 ]; then
	chmod 0555 "$bin_dir"
	if out=$(install --version v0.4.0 2>&1); then fail "installed without sudo: $out"; fi
	echo "$out" | grep -q 'there is no sudo.*--bin-dir' || fail "no sudo: $out"
	printf '#!/bin/sh\necho called >> "%s"\n[ -z "${SUDO_FAILS:-}" ] || exit 1\nchmod 0755 "%s"\n"$@"\nr=$?\nchmod 0555 "%s"\nexit $r\n' \
		"$work/sudo.log" "$bin_dir" "$bin_dir" > "$path/sudo"
	chmod 0755 "$path/sudo"
	if out=$(install --version v0.5.1-tampered 2>&1); then fail "sudo: installed a tampered release"; fi
	[ ! -e "$work/sudo.log" ] || fail "sudo used before the download was verified"
	if out=$(SUDO_FAILS=1 install --version v0.4.0 2>&1); then fail "sudo refused, yet installed"; fi
	echo "$out" | grep -q 'could not install' && [ "$("$bin" version)" = 0.5.0 ] || fail "sudo refused: $out"
	out=$(install --version v0.4.0 2>&1) || fail "sudo install: $out"
	[ "$("$bin" version)" = 0.4.0 ] && [ "$(ls -A "$bin_dir")" = kt ] || fail "sudo install: $out"
	rm -f "$path/sudo"
	chmod 0755 "$bin_dir"
	pass "without write access only the last step uses sudo"
fi

# Exercise host setup without installing services or requiring root or Btrfs.
# The download, version check, checksums and file writes still run normally.
fixture=$rel/v0.6.0
mkdir -p "$fixture" "$work/host-tools"
cp examples/systemd/*.service examples/systemd/*.target "$fixture/"
cat > "$fixture/kt-linux-$host" <<'KT'
#!/bin/sh
set -eu
case "$*" in
version) echo 0.6.0; exit 0 ;;
esac
printf '%s\n' "$*" >> "$HOST_LOG"
case "$1 $2" in
'worker preflight') [ -z "${FAIL_PREFLIGHT:-}" ] ;;
'node join')
	[ -n "${KONTINER_JOIN_TOKEN:-}" ]
	[ "$3" = --data-dir ]
	printf '{"nodeName":"worker-a"}\n' > "$4/cluster.json"
	;;
'master user')
	for arg; do out=$arg; done
	mkdir -p "$out"
	for f in ca.crt client.crt client.key; do printf 'test\n' > "$out/$f"; done
	;;
'context add')
	cfg=${KONTINER_CONFIG:-$HOME/.kontiner/config.json}
	printf '%s\n' "$*" > "$cfg"
	;;
'context remove') : > "${KONTINER_CONFIG:-$HOME/.kontiner/config.json}" ;;
'get nodes') [ -s "$KONTINER_CONFIG" ] ;;
'node token') printf 'enrollment token (valid 1h): test-token\ncluster CA: test-fingerprint\n' ;;
*) exit 1 ;;
esac
KT
(cd "$fixture" && sha256sum "kt-linux-$host" kontiner-*.service kontiner-control-plane.target > SHA256SUMS)
cat > "$work/host-tools/id" <<'ID'
#!/bin/sh
echo 0
ID
cat > "$work/host-tools/getent" <<'GETENT'
#!/bin/sh
[ "$1 $2" != "passwd ${TEST_USER:-}" ] || [ -z "${TEST_USER:-}" ] || echo "$TEST_USER:x:1000:1000::$TEST_HOME:/bin/sh"
exit 0
GETENT
cat > "$work/host-tools/runuser" <<'RUNUSER'
#!/bin/sh
shift 3
exec "$@"
RUNUSER
cat > "$work/host-tools/systemctl" <<'SYSTEMCTL'
#!/bin/sh
printf '%s\n' "$*" >> "$HOST_LOG"
case "$*" in
'is-active --quiet kontiner-master.service'|'is-active --quiet kontiner-master-worker.service')
	grep -q '^restart kontiner-control-plane.target$' "$HOST_LOG" ;;
'is-active --quiet kontiner-worker.service') grep -q '^restart kontiner-worker.service$' "$HOST_LOG" ;;
is-enabled*) exit 1 ;;
daemon-reload|enable*|restart*|disable*|stop*|reset-failed*) ;;
*) exit 1 ;;
esac
SYSTEMCTL
# Btrfs stand-ins: a directory counts as Btrfs once the fake mount marks it.
cat > "$work/host-tools/stat" <<'STAT'
#!/bin/sh
for dir; do :; done
if [ -e "$dir/.fake-btrfs" ]; then echo btrfs; else echo ext2/ext3; fi
STAT
cat > "$work/host-tools/mkfs.btrfs" <<'MKFS'
#!/bin/sh
for image; do :; done
printf 'mkfs.btrfs %s\n' "$image" >> "$HOST_LOG"
printf 'btrfs\n' > "$image"
MKFS
cat > "$work/host-tools/mount" <<'MOUNT'
#!/bin/sh
printf 'mount %s\n' "$*" >> "$HOST_LOG"
: > "$1/.fake-btrfs"
MOUNT
# Uninstall stand-ins: nothing here may touch the real host.
cat > "$work/host-tools/umount" <<'UMOUNT'
#!/bin/sh
printf 'umount %s\n' "$*" >> "$HOST_LOG"
rm -f "$1/.fake-btrfs"
UMOUNT
cat > "$work/host-tools/mountpoint" <<'MOUNTPOINT'
#!/bin/sh
for dir; do :; done
[ -e "$dir/.fake-btrfs" ]
MOUNTPOINT
cat > "$work/host-tools/runc" <<'RUNC'
#!/bin/sh
root=$2
case $3 in
list) for c in "$root"/c-*; do [ -e "$c" ] && basename "$c"; done; exit 0 ;;
delete) printf 'runc delete %s\n' "$5" >> "$HOST_LOG"; rm -f "$root/$5" ;;
*) exit 1 ;;
esac
RUNC
cat > "$work/host-tools/nft" <<'NFT'
#!/bin/sh
case $1 in list) exit 0 ;; delete) printf 'nft %s\n' "$*" >> "$HOST_LOG" ;; *) exit 1 ;; esac
NFT
cat > "$work/host-tools/ip" <<'IP'
#!/bin/sh
case "$*" in
'link show kontiner0') exit 0 ;;
'link delete kontiner0') printf 'ip %s\n' "$*" >> "$HOST_LOG" ;;
'-4 -o route get 1.1.1.1') [ -n "${FAKE_SRC:-}" ] && echo "1.1.1.1 via 10.9.9.9 dev eth0 src $FAKE_SRC uid 0" ;;
'-4 -o addr show scope global')
	printf '%s\n' "${FAKE_ADDRS:-}" | tr ',' '\n' | awk 'NF { printf "%d: %s    inet %s brd 0.0.0.0 scope global\n", NR + 1, $1, $2 }' ;;
# Every address this host holds; unset means ip cannot tell.
'-4 -o addr show')
	[ -n "${FAKE_HELD+x}" ] || exit 1
	printf 'lo 127.0.0.1/8,%s\n' "$FAKE_HELD" | tr ',' '\n' | awk 'NF { printf "%d: %s    inet %s scope host\n", NR, $1, $2 }' ;;
*) exit 1 ;;
esac
IP
# ufw stand-in: active only with FAKE_UFW=1; a rule given twice is skipped.
cat > "$work/host-tools/ufw" <<'UFW'
#!/bin/sh
case $1 in
status) if [ -n "${FAKE_UFW:-}" ]; then echo 'Status: active'; else echo 'Status: inactive'; fi; exit 0 ;;
reload) printf 'ufw reload\n' >> "$HOST_LOG"; echo 'Firewall reloaded'; exit 0 ;;
esac
if grep -qxF "ufw $*" "$HOST_LOG" 2>/dev/null; then echo 'Skipping adding existing rule'; exit 0; fi
printf 'ufw %s\n' "$*" >> "$HOST_LOG"
echo 'Rule added'
UFW
printf '#!/bin/sh\nexit 1\n' > "$work/host-tools/firewall-cmd"
for tool in userdel groupdel; do
	printf '#!/bin/sh\nprintf "%s %%s\\n" "$*" >> "$HOST_LOG"\n' "$tool" > "$work/host-tools/$tool"
done
printf '#!/bin/sh\nexit 1\n' > "$work/host-tools/btrfs"
chmod 0755 "$work/host-tools/"*

setup_host() {
	# Relocate paths in the test copy only; service mode installs to fixed paths.
	sed "s|^config_dir=/etc/kontiner$|config_dir=$host_dir/config|; s|^unit_dir=/etc/systemd/system$|unit_dir=$host_dir/units|; s|^fstab=/etc/fstab$|fstab=$host_dir/fstab|; s|^ufw_before=/etc/ufw/before.rules$|ufw_before=$host_dir/before.rules|; s|/usr/local/bin|$host_dir/bin|g" \
		"$root/install.sh" > "$host_dir/install.sh"
	env PATH="$work/host-tools:$PATH" HOST_LOG="$host_dir/calls" CURL_CA_BUNDLE="$work/ca.pem" \
		KONTINER_RELEASES_URL="$releases" "$sh_bin" "$host_dir/install.sh" --version v0.6.0 "$@"
}

host_dir=$work/host-master
mkdir -p "$host_dir"
out=$(setup_host master --address 10.0.0.5 --worker-data-dir "$host_dir/data" 2>&1) || fail "master setup: $out"
grep -q 'KONTINER_MASTER_LISTEN=10.0.0.5:9433' "$host_dir/config/master.env" || fail "master bind address"
grep -q 'KONTINER_SYSTEM_WORKER_SERVER=https://10.0.0.5:9433' "$host_dir/config/master-worker.env" || fail "system worker server URL"
grep -q '^restart kontiner-control-plane.target$' "$host_dir/calls" || fail "master target not started"
[ -f "$host_dir/units/kontiner-control-plane.target" ] && [ -f "$host_dir/config/admin-context.json" ] || fail "incomplete master install"
echo "$out" | grep -q 'Kontiner master 0.6.0 is ready' || fail "master did not report ready: $out"
echo "$out" | grep -q "^  curl .*/download/v0.6.0/install.sh | sudo env KONTINER_JOIN_TOKEN=test-token sh -s -- worker --server https://10.0.0.5:9433 --ca-sha256 test-fingerprint --version v0.6.0$" ||
	fail "master did not print a ready worker command: $out"
grep -qx 'KONTINER_MASTER_ADVERTISE=10.0.0.5' "$host_dir/config/master.env" || fail "advertise: $(cat "$host_dir/config/master.env")"
! grep -q '^ufw ' "$host_dir/calls" || fail "changed an inactive ufw: $(grep '^ufw ' "$host_dir/calls")"
pass 'master setup configured the target, admin context, and a ready worker install command'

# Rerun without --address keeps the installed address; --advertise adds names.
out=$(setup_host master --advertise kontiner.lab.example,10.0.0.5 2>&1) || fail "master rerun: $out"
grep -qx 'KONTINER_MASTER_ADVERTISE=10.0.0.5,kontiner.lab.example' "$host_dir/config/master.env" &&
	grep -qx 'KONTINER_MASTER_LISTEN=10.0.0.5:9433' "$host_dir/config/master.env" || fail "advertise update: $(cat "$host_dir/config/master.env")"
echo "$out" | grep -q 'certificate names: 10.0.0.5,kontiner.lab.example' || fail "advertise summary: $out"
if out=$(setup_host master --advertise 'bad name' 2>&1); then fail 'accepted a bad --advertise'; fi
pass 'master rerun keeps its address and --advertise adds certificate names'

# As root without a role: refused where a service runs, whose kt it would not
# touch, and otherwise a system-wide CLI.
if out=$(setup_host 2>&1); then fail 'root CLI install on a master host'; fi
echo "$out" | grep -q 'this host runs the Kontiner master.*sh -s -- master --version' || fail "root CLI on a master: $out"
master_host=$host_dir host_dir=$work/host-cli
mkdir -p "$host_dir"
out=$(setup_host 2>&1) || fail "root CLI: $out"
[ "$("$host_dir/bin/kt" version)" = 0.6.0 ] || fail "root CLI is not in the system directory: $out"
host_dir=$master_host
pass 'root without a role is refused on a service host and installs system-wide elsewhere'

# A master whose address left this host (a laptop on another network) moves
# on rerun: never silently without a terminal, and with --address it rewrites
# the listener, certificate names, and system worker URL.
host_dir=$work/host-moved
mkdir -p "$host_dir"
out=$(FAKE_HELD='eth0 10.0.0.5/24' setup_host master --address 10.0.0.5 --advertise kontiner.lab.example --worker-data-dir "$host_dir/data" 2>&1) ||
	fail "master before move: $out"
out=$(FAKE_HELD='eth0 10.0.0.5/24' setup_host master 2>&1 </dev/null) || fail "rerun with the address still held: $out"
grep -qx 'KONTINER_MASTER_LISTEN=10.0.0.5:9433' "$host_dir/config/master.env" || fail 'moved while the address was still held'
moved='FAKE_SRC=192.168.1.20 FAKE_ADDRS=eth0\ 192.168.1.20/24 FAKE_HELD=eth0\ 192.168.1.20/24'
if out=$(eval "$moved" setup_host master 2>&1 </dev/null); then fail 'moved without a terminal or --address'; fi
echo "$out" | grep -q 'master address 10.0.0.5 is no longer on this host; pass --address' || fail "missing address message: $out"
grep -qx 'KONTINER_MASTER_LISTEN=10.0.0.5:9433' "$host_dir/config/master.env" || fail 'a refused move changed master.env'
out=$(eval "$moved" setup_host master --address 192.168.1.20 2>&1) || fail "move: $out"
grep -qx 'KONTINER_MASTER_LISTEN=192.168.1.20:9433' "$host_dir/config/master.env" &&
	grep -qx 'KONTINER_MASTER_ADVERTISE=192.168.1.20,kontiner.lab.example' "$host_dir/config/master.env" ||
	fail "moved master.env: $(cat "$host_dir/config/master.env")"
grep -qx 'KONTINER_SYSTEM_WORKER_SERVER=https://192.168.1.20:9433' "$host_dir/config/master-worker.env" &&
	grep -qx 'KONTINER_SYSTEM_WORKER_ADVERTISE=192.168.1.20' "$host_dir/config/master-worker.env" ||
	fail "moved master-worker.env: $(cat "$host_dir/config/master-worker.env")"
echo "$out" | grep -q 'moving the master from 10.0.0.5 to 192.168.1.20' && echo "$out" | grep -q 'workers on other hosts still use https://10.0.0.5:9433' ||
	fail "move messages: $out"
pass 'master rerun moves to a new address only when the installed one left this host'
host_dir=$work/host-master

# Run through sudo: the invoking user gets credentials and a context of their own.
mkdir -p "$host_dir/home"
out=$(SUDO_USER=alice TEST_USER=alice TEST_HOME="$host_dir/home" setup_host master --address 10.0.0.5 --worker-data-dir "$host_dir/data" 2>&1) ||
	fail "master setup via sudo: $out"
creds=$host_dir/home/.kontiner/credentials/master
for f in ca.crt client.crt client.key; do
	cmp -s "$creds/$f" "$host_dir/config/admin/$f" || fail "user credential $f not copied"
done
[ "$(stat -c %a "$creds/client.key")" = 600 ] && [ "$(stat -c %a "$creds")" = 700 ] || fail 'user credentials not private'
grep -q "^context add master --server https://10.0.0.5:9433 --credentials $creds --use$" "$host_dir/home/.kontiner/config.json" ||
	fail "user context: $(cat "$host_dir/home/.kontiner/config.json" 2>&1)"
echo "$out" | grep -q 'added context master for alice' || fail "user context message: $out"
pass 'master setup via sudo gave the invoking user a private credential copy and a context'

host_dir=$work/host-worker
mkdir -p "$host_dir"
out=$(KONTINER_JOIN_TOKEN=test-secret setup_host worker --server https://10.0.0.5:9433 \
	--ca-sha256 sha256:test-fingerprint --name worker-a --worker-data-dir "$host_dir/data" 2>&1) || fail "worker setup: $out"
grep -q '^restart kontiner-worker.service$' "$host_dir/calls" || fail "worker service not started"
grep -q "^RequiresMountsFor=$host_dir/data$" "$host_dir/units/kontiner-worker.service.d/20-kontiner-data-dir.conf" || fail "missing worker mount dependency"
out=$(setup_host worker 2>&1) || fail "worker upgrade: $out"
[ "$(grep -c '^node join ' "$host_dir/calls")" = 1 ] || fail "worker upgrade tried to enroll again"
! grep -R test-secret "$host_dir/config" "$host_dir/units" "$host_dir/calls" || fail "worker token persisted"
printf '\ntampered\n' >> "$fixture/kontiner-worker.service"
before=$(grep -E '^(daemon-reload|enable |restart )' "$host_dir/calls")
before_files=$(sha256sum "$host_dir/bin/kt" "$host_dir/units/kontiner-worker.service")
if out=$(setup_host worker 2>&1); then fail 'accepted a tampered unit'; fi
echo "$out" | grep -q 'checksum mismatch for kontiner-worker.service' || fail "tampered unit: $out"
[ "$(grep -E '^(daemon-reload|enable |restart )' "$host_dir/calls")" = "$before" ] || fail "tampered unit changed services"
[ "$(sha256sum "$host_dir/bin/kt" "$host_dir/units/kontiner-worker.service")" = "$before_files" ] || fail "tampered unit replaced installed files"
pass 'worker setup reused enrollment, preserved its mount, and refused a tampered unit'

host_dir=$work/host-btrfs
mkdir -p "$host_dir"
data=$host_dir/data
if out=$(FAIL_PREFLIGHT=1 setup_host master --address 10.0.0.5 --worker-data-dir "$data" --no-btrfs-image 2>&1); then fail 'preflight failure ignored'; fi
echo "$out" | grep -q -- "rerun without --no-btrfs-image" || fail "no --no-btrfs-image hint: $out"
[ ! -e "$data.img" ] || fail '--no-btrfs-image still created an image'
if out=$(setup_host master --address 10.0.0.5 --worker-data-dir "$data" --btrfs-image 1G --no-btrfs-image 2>&1); then fail 'accepted both image flags'; fi
if out=$(setup_host master --address 10.0.0.5 --worker-data-dir "$data" --btrfs-image 30 2>&1); then fail 'accepted a size without unit'; fi
echo "$out" | grep -q 'needs a size such as' || fail "bad size message: $out"
: > "$data/keep"
if out=$(setup_host master --address 10.0.0.5 --worker-data-dir "$data" 2>&1); then fail 'mounted over a non-empty directory'; fi
echo "$out" | grep -q 'is not empty' || fail "non-empty message: $out"
[ ! -e "$data.img" ] && [ ! -e "$host_dir/fstab" ] || fail 'non-empty directory still created an image'
rm "$data/keep"
printf '# keep me\n' > "$host_dir/fstab"
out=$(setup_host master --address 10.0.0.5 --worker-data-dir "$data" 2>&1) || fail "btrfs image setup: $out"
echo "$out" | grep -q "creating a 30G Btrfs image at $data.img" || fail "default image size: $out"
[ "$(stat -c %s "$data.img")" -gt 0 ] && grep -q "^mkfs.btrfs $data.img$" "$host_dir/calls" || fail 'image not formatted'
grep -qx "$data.img $data btrfs loop,nofail 0 0" "$host_dir/fstab" && grep -qx '# keep me' "$host_dir/fstab" || fail "fstab: $(cat "$host_dir/fstab")"
grep -q "^mount $data$" "$host_dir/calls" && grep -q '^restart kontiner-control-plane.target$' "$host_dir/calls" || fail 'not mounted or not started'
out=$(setup_host master --address 10.0.0.5 --worker-data-dir "$data" --btrfs-image 1G 2>&1) || fail "btrfs image rerun: $out"
[ "$(grep -c "^mount " "$host_dir/calls")" = 1 ] && [ "$(grep -c "$data.img" "$host_dir/fstab")" = 1 ] || fail 'rerun mounted or added fstab again'
rm "$data/.fake-btrfs"
out=$(setup_host master --address 10.0.0.5 --worker-data-dir "$data" --btrfs-image 1G 2>&1) || fail "btrfs remount: $out"
[ "$(grep -c '^mkfs.btrfs ' "$host_dir/calls")" = 1 ] && [ "$(grep -c "$data.img" "$host_dir/fstab")" = 1 ] || fail 'remount reformatted or duplicated fstab'
pass 'a non-Btrfs data directory gets a 30G image by default: formatted once, one fstab entry, never over data'

# Explicit values still win over the defaults.
host_dir=$work/host-explicit
mkdir -p "$host_dir"
out=$(FAKE_SRC=192.168.1.20 FAKE_ADDRS='eth0 192.168.1.20/24' setup_host master --address 10.1.2.3 \
	--advertise api.lab.example --worker-data-dir "$host_dir/sysdata" --btrfs-image 5G 2>&1) || fail "explicit master: $out"
grep -qx 'KONTINER_MASTER_LISTEN=10.1.2.3:9433' "$host_dir/config/master.env" &&
	grep -qx 'KONTINER_MASTER_ADVERTISE=10.1.2.3,api.lab.example' "$host_dir/config/master.env" &&
	grep -qx "KONTINER_SYSTEM_WORKER_DATA_DIR=$host_dir/sysdata" "$host_dir/config/master-worker.env" || fail "explicit master config: $out"
echo "$out" | grep -q "creating a 5G Btrfs image at $host_dir/sysdata.img" || fail "explicit image size: $out"
cp examples/systemd/kontiner-worker.service "$fixture/" # undo the tampering test above
host_dir=$work/host-explicit-worker
mkdir -p "$host_dir"
out=$(KONTINER_JOIN_TOKEN=t setup_host worker --server https://10.1.2.3:9433 --ca-sha256 sha256:x --name w-9 \
	--worker-data-dir "$host_dir/wdata" --btrfs-image 2G 2>&1) || fail "explicit worker: $out"
echo "$out" | grep -q "creating a 2G Btrfs image at $host_dir/wdata.img" || fail "explicit worker image: $out"
grep -q "^node join --data-dir $host_dir/wdata --server https://10.1.2.3:9433 --ca-sha256 sha256:x --name w-9$" "$host_dir/calls" || fail "explicit join: $(cat "$host_dir/calls")"
host_dir=$work/host-explicit-noimg
mkdir -p "$host_dir"
out=$(KONTINER_JOIN_TOKEN=t setup_host worker --server https://10.1.2.3:9433 --ca-sha256 sha256:x \
	--worker-data-dir "$host_dir/wdata" --no-btrfs-image 2>&1) || fail "worker --no-btrfs-image: $out"
[ ! -e "$host_dir/wdata.img" ] || fail 'worker --no-btrfs-image created an image'
pass 'explicit --address, --advertise, --worker-data-dir, --btrfs-image, --no-btrfs-image, and --name override the defaults'

# A new master without --address picks this host's private IPv4.
host_dir=$work/host-autoaddr
mkdir -p "$host_dir"
out=$(FAKE_SRC=203.0.113.7 FAKE_ADDRS='docker0 172.17.0.1/16,kontiner0 10.88.0.1/24,wlp2s0 192.168.13.2/24' \
	setup_host master --worker-data-dir "$host_dir/data" 2>&1) || fail "auto address: $out"
grep -qx 'KONTINER_MASTER_LISTEN=192.168.13.2:9433' "$host_dir/config/master.env" || fail "auto address: $(cat "$host_dir/config/master.env")"
echo "$out" | grep -q 'using private IPv4 192.168.13.2' || fail "auto address message: $out"
host_dir=$work/host-autoaddr2
mkdir -p "$host_dir"
out=$(FAKE_SRC=192.168.1.20 FAKE_ADDRS='eth0 192.168.1.20/24' setup_host master --worker-data-dir "$host_dir/data" 2>&1) || fail "route address: $out"
grep -qx 'KONTINER_MASTER_LISTEN=192.168.1.20:9433' "$host_dir/config/master.env" || fail 'route source address not used'
host_dir=$work/host-noaddr
mkdir -p "$host_dir"
if out=$(FAKE_SRC=203.0.113.7 FAKE_ADDRS='eth0 203.0.113.7/24' setup_host master --worker-data-dir "$host_dir/data" 2>&1); then fail 'used a public address'; fi
echo "$out" | grep -q 'no private IPv4 found' || fail "no private address message: $out"
host_dir=$work/host-multiaddr
mkdir -p "$host_dir"
out=$(FAKE_SRC=192.168.1.20 FAKE_ADDRS='eth0 192.168.1.20/24,docker0 172.17.0.1/16,eth1 10.32.57.57/24' \
	setup_host master --worker-data-dir "$host_dir/data" 2>&1 </dev/null) || fail "several addresses: $out"
grep -qx 'KONTINER_MASTER_LISTEN=192.168.1.20:9433' "$host_dir/config/master.env" || fail 'several addresses: route source not first'
echo "$out" | grep -q 'this host also has 10.32.57.57 (pass --address' || fail "several addresses message: $out"
pass 'master without --address uses the private IPv4 (route source, else a non-bridge interface) and, without a terminal, names the other addresses'
host_dir=$work/host-btrfs

# An active ufw gets the API port (master), instance DNS and forwarding on
# kontiner0, and IP-in-IP in before.rules, once.
ufw_before_rules() {
	printf '%s\n' '*filter' ':ufw-before-input - [0:0]' '-A ufw-before-input -i lo -j ACCEPT' \
		"# don't delete the 'COMMIT' line or these rules won't be processed" COMMIT > "$host_dir/before.rules"
}
host_dir=$work/host-ufw-master
mkdir -p "$host_dir"
ufw_before_rules
out=$(FAKE_UFW=1 setup_host master --address 10.0.0.5 --worker-data-dir "$host_dir/data" 2>&1) || fail "ufw master: $out"
for rule in 'allow 9433/tcp comment Kontiner API' 'allow in on kontiner0 to any port 53 comment Kontiner instance DNS' \
	'route allow in on kontiner0 comment Kontiner instance traffic' 'route allow out on kontiner0 comment Kontiner instance traffic'; do
	grep -qxF "ufw $rule" "$host_dir/calls" || fail "ufw master: missing '$rule' in $(grep '^ufw' "$host_dir/calls")"
done
! grep -q '30000:32767' "$host_dir/calls" || fail 'opened NodePorts without --open-nodeports'
[ "$(grep -c '^-A ufw-before-input -p 4 -j ACCEPT$' "$host_dir/before.rules")" = 1 ] || fail "before.rules: $(cat "$host_dir/before.rules")"
awk '/-p 4 -j ACCEPT/ { ipip = NR } /^COMMIT/ { commit = NR } END { exit !(ipip && ipip < commit) }' "$host_dir/before.rules" || fail 'IP-in-IP rule after COMMIT'
[ -f "$host_dir/before.rules.kontiner.bak" ] && [ "$(grep -c '^ufw reload$' "$host_dir/calls")" = 1 ] || fail 'no backup or reload'
grep -q "^-A ufw-user-input\|^-A ufw-before-input -i lo" "$host_dir/before.rules" || fail 'before.rules lost its rules'
out=$(FAKE_UFW=1 setup_host master 2>&1) || fail "ufw master rerun: $out"
[ "$(grep -c '^-A ufw-before-input -p 4' "$host_dir/before.rules")" = 1 ] && [ "$(grep -c '^ufw reload$' "$host_dir/calls")" = 1 ] &&
	[ "$(grep -c '^ufw allow 9433/tcp' "$host_dir/calls")" = 1 ] || fail 'ufw rerun duplicated rules'
pass 'master with an active ufw allows the API port, instance DNS, forwarding, and IP-in-IP once'

host_dir=$work/host-ufw-worker
mkdir -p "$host_dir"
ufw_before_rules
out=$(FAKE_UFW=1 KONTINER_JOIN_TOKEN=t setup_host worker --server https://10.0.0.5:9433 --ca-sha256 sha256:x \
	--worker-data-dir "$host_dir/data" --open-nodeports 2>&1) || fail "ufw worker: $out"
grep -qxF 'ufw allow 30000:32767/tcp comment Kontiner NodePorts' "$host_dir/calls" &&
	grep -qxF 'ufw allow in on kontiner0 to any port 53 comment Kontiner instance DNS' "$host_dir/calls" || fail "ufw worker: $(grep '^ufw' "$host_dir/calls")"
! grep -q '9433/tcp' "$host_dir/calls" || fail 'worker opened the API port'
grep -q '^-A ufw-before-input -p 4 -j ACCEPT$' "$host_dir/before.rules" || fail 'worker: no IP-in-IP rule'
host_dir=$work/host-ufw-off
mkdir -p "$host_dir"
ufw_before_rules
out=$(FAKE_UFW=1 KONTINER_JOIN_TOKEN=t setup_host worker --server https://10.0.0.5:9433 --ca-sha256 sha256:x \
	--worker-data-dir "$host_dir/data" --no-firewall 2>&1) || fail "ufw --no-firewall: $out"
! grep -q '^ufw ' "$host_dir/calls" && ! grep -q -- '-p 4' "$host_dir/before.rules" || fail '--no-firewall changed ufw'
if out=$(setup_host worker --no-firewall --open-nodeports 2>&1); then fail 'accepted --no-firewall with --open-nodeports'; fi
if out=$(setup_host --no-firewall 2>&1); then fail 'accepted --no-firewall for the CLI'; fi
pass 'worker with ufw opens NodePorts only on request, never the API port, and --no-firewall leaves ufw alone'

# Without mkfs.btrfs, --btrfs-image installs btrfs-progs first. Only the
# tools below are on PATH, so a real mkfs.btrfs on the runner cannot hide it.
host_dir=$work/host-noprogs
mkdir -p "$host_dir" "$work/tools-noprogs"
cp "$work/host-tools/"* "$work/tools-noprogs/"
rm "$work/tools-noprogs/mkfs.btrfs"
cat > "$work/tools-noprogs/apt-get" <<APT
#!/bin/sh
printf 'apt-get %s\n' "\$*" >> "\$HOST_LOG"
case "\$*" in *install*btrfs-progs*) cp "$work/host-tools/mkfs.btrfs" "$work/tools-noprogs/mkfs.btrfs" ;; esac
APT
chmod 0755 "$work/tools-noprogs/apt-get"
mkbin "$work/bin-noprogs" curl cp ls df truncate sed sort head tail wc flock sleep date basename dirname env tee
# This script defines an install() helper; link the real binary from a fresh shell.
ln -sf "$(sh -c 'command -v install')" "$work/bin-noprogs/install"
out=$(env PATH="$work/tools-noprogs:$work/bin-noprogs" HOST_LOG="$host_dir/calls" CURL_CA_BUNDLE="$work/ca.pem" \
	KONTINER_RELEASES_URL="$releases" KONTINER_JOIN_TOKEN=t "$sh_bin" "$(sed "s|^config_dir=/etc/kontiner$|config_dir=$host_dir/config|; s|^unit_dir=/etc/systemd/system$|unit_dir=$host_dir/units|; s|^fstab=/etc/fstab$|fstab=$host_dir/fstab|; s|/usr/local/bin|$host_dir/bin|g" "$root/install.sh" > "$host_dir/install.sh" && echo "$host_dir/install.sh")" \
	--version v0.6.0 worker --server https://10.0.0.5:9433 --ca-sha256 sha256:x --worker-data-dir "$host_dir/data" 2>&1) || fail "btrfs-progs install: $out"
grep -q '^apt-get install -y -q btrfs-progs$' "$host_dir/calls" && grep -q "^mkfs.btrfs $host_dir/data.img$" "$host_dir/calls" || fail "btrfs-progs: $(cat "$host_dir/calls")"
pass 'a missing mkfs.btrfs is installed with btrfs-progs before the image is made'

# A data directory already on Btrfs needs no image, but a missing btrfs tool
# is still installed: the worker uses it for volumes.
host_dir=$work/host-notool
mkdir -p "$host_dir/data" "$work/tools-notool"
: > "$host_dir/data/.fake-btrfs"
cp "$work/tools-noprogs/"* "$work/tools-notool/"
rm -f "$work/tools-notool/btrfs" "$work/tools-notool/mkfs.btrfs"
cat > "$work/tools-notool/apt-get" <<APT
#!/bin/sh
printf 'apt-get %s\n' "\$*" >> "\$HOST_LOG"
case "\$*" in *install*btrfs-progs*) cp "$work/host-tools/btrfs" "$work/host-tools/mkfs.btrfs" "$work/tools-notool/" ;; esac
APT
chmod 0755 "$work/tools-notool/apt-get"
out=$(env PATH="$work/tools-notool:$work/bin-noprogs" HOST_LOG="$host_dir/calls" CURL_CA_BUNDLE="$work/ca.pem" \
	KONTINER_RELEASES_URL="$releases" KONTINER_JOIN_TOKEN=t "$sh_bin" "$(sed "s|^config_dir=/etc/kontiner$|config_dir=$host_dir/config|; s|^unit_dir=/etc/systemd/system$|unit_dir=$host_dir/units|; s|^fstab=/etc/fstab$|fstab=$host_dir/fstab|; s|/usr/local/bin|$host_dir/bin|g" "$root/install.sh" > "$host_dir/install.sh" && echo "$host_dir/install.sh")" \
	--version v0.6.0 worker --server https://10.0.0.5:9433 --ca-sha256 sha256:x --worker-data-dir "$host_dir/data" 2>&1) || fail "btrfs tool install: $out"
grep -q '^apt-get install -y -q btrfs-progs$' "$host_dir/calls" && ! grep -q '^mkfs.btrfs ' "$host_dir/calls" && [ ! -e "$host_dir/data.img" ] ||
	fail "btrfs tool: $(cat "$host_dir/calls")"
pass 'a missing btrfs tool is installed even when the data directory is already on Btrfs'
host_dir=$work/host-btrfs

# Uninstall the master from the --btrfs-image host above.
uninstall_host() {
	sed "s|^config_dir=/etc/kontiner$|config_dir=$host_dir/config|; s|^unit_dir=/etc/systemd/system$|unit_dir=$host_dir/units|; s|^fstab=/etc/fstab$|fstab=$host_dir/fstab|; s|^cgroup_root=/sys/fs/cgroup$|cgroup_root=$host_dir/cgroup|; s|/usr/local/bin|$host_dir/bin|g; s|/var/lib/kontiner|$host_dir/var-kontiner|g" \
		"$root/uninstall.sh" > "$host_dir/uninstall.sh"
	env PATH="$work/host-tools:$PATH" HOST_LOG="$host_dir/calls" "$sh_bin" "$host_dir/uninstall.sh" "$@" </dev/null
}
mkdir -p "$data/runc" "$data/bootstrap/runc" "$host_dir/cgroup/kontiner/c-1" "$host_dir/cgroup/kontiner-bootstrap/c-2"
: > "$data/runc/c-1"
: > "$data/bootstrap/runc/c-2"
: > "$data/volume-data"
out=$(uninstall_host 2>&1) || fail "uninstall: $out"
grep -q '^disable --now kontiner-master.service$' "$host_dir/calls" || fail "master not disabled: $(cat "$host_dir/calls")"
grep -q '^runc delete c-1$' "$host_dir/calls" && grep -q '^runc delete c-2$' "$host_dir/calls" || fail 'containers not removed'
[ ! -e "$host_dir/cgroup/kontiner" ] && [ ! -e "$host_dir/cgroup/kontiner-bootstrap" ] || fail 'cgroups left'
grep -q '^nft delete table inet kontiner$' "$host_dir/calls" && grep -q '^nft delete table bridge kontiner$' "$host_dir/calls" &&
	grep -q '^nft delete table inet kontiner_ct$' "$host_dir/calls" && grep -q '^nft delete table inet kontiner_nat$' "$host_dir/calls" &&
	grep -q '^ip link delete kontiner0$' "$host_dir/calls" || fail 'network not removed'
[ -z "$(ls -A "$host_dir/units")" ] && [ ! -e "$host_dir/bin/kt" ] || fail "units or binary left: $(ls -R "$host_dir/units")"
[ -e "$data/volume-data" ] && [ -e "$data.img" ] && [ -f "$host_dir/config/master.env" ] || fail 'default uninstall removed data'
if out=$(uninstall_host --purge 2>&1); then fail 'purged without confirmation'; fi
echo "$out" | grep -q 'rerun with --yes' || fail "purge confirmation: $out"
[ -e "$data/volume-data" ] || fail 'unconfirmed purge removed data'
mkdir -p "$host_dir/var-kontiner-master"
out=$(uninstall_host --purge --yes 2>&1) || fail "purge: $out"
grep -q "^umount $data$" "$host_dir/calls" || fail 'image not unmounted'
[ ! -e "$data" ] && [ ! -e "$data.img" ] && [ ! -e "$host_dir/config" ] && [ ! -e "$host_dir/var-kontiner-master" ] || fail "purge left data: $out"
[ "$(cat "$host_dir/fstab")" = '# keep me' ] || fail "fstab after purge: $(cat "$host_dir/fstab")"
grep -q '^userdel kontiner-master$' "$host_dir/calls" || fail 'user not removed'
out=$(uninstall_host --purge --yes 2>&1) || fail "second purge: $out"

host_dir=$work/host-master
out=$(SUDO_USER=alice TEST_USER=alice TEST_HOME="$host_dir/home" uninstall_host --purge --yes 2>&1) || fail "purge via sudo: $out"
[ ! -e "$host_dir/home/.kontiner/credentials/master" ] || fail 'user credentials left'
[ ! -s "$host_dir/home/.kontiner/config.json" ] || fail "user context left: $(cat "$host_dir/home/.kontiner/config.json")"
pass 'uninstall.sh stops containers, removes services and network, keeps data by default, and --purge removes data, image, and fstab entry'

echo "install.sh: all checks passed with $sh_bin"
