# Master setup

The master runs the control plane: the API and authentication, the scheduler and controllers, and etcd. It validates manifests, schedules workloads, reconciles state, and publishes route configuration to Traefik (`kt setup traefik`).

By default, etcd runs inside the master process and stores its data in `<data-dir>/master/etcd`. The master can also use an external etcd cluster through `--etcd-endpoints` and the TLS flags. If Vault is used, the [external plugin](../DESIGN.md#secret-vault-dan-inisialisasi-ala-incus) is installed once the API is ready.

## Prerequisites

- A Linux amd64/arm64 host with systemd and cgroup v2.
- `runc`, `btrfs-progs`, `iproute2`, `nftables`, and `util-linux` for the system worker on the master host ([worker prerequisites](setup-worker.md#prerequisites)).
- Storage for etcd with scheduled backups.
- A stable private IPv4 address (or DNS name) for the API endpoint.

## Install the master

One command, with no required options. The installer installs the latest release:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sudo sh -s -- master
```

The installer sets up the master until it is ready to use:

1. Downloads `kt` and the systemd units from the same tag, then verifies their SHA-256.
2. Picks the master address: the host's private IPv4 (the source address of the
   default route, or the first private address outside bridges such as
   `docker0` and `kontiner0`). When the host has several private addresses and
   the installer runs in a terminal, it lists them and asks which one workers
   and clients reach; without a terminal it takes the first and names the
   others.
3. Makes sure the system worker's data directory is on Btrfs. If it is not, it
   creates a sparse 30G Btrfs image at `/var/lib/kontiner-system-worker.img`
   (installing `btrfs-progs` first if `mkfs.btrfs` is missing), records it in
   `/etc/fstab`, and mounts it. With the data directory already on Btrfs, it
   still installs `btrfs-progs` when the `btrfs` tool is missing.
4. If ufw is active, opens the API port, DNS and forwarding on `kontiner0`, and
   IP-in-IP between nodes ([host firewall](networking.md#host-firewall)). Then
   runs the preflight.
5. Creates the `kontiner-master` account, writes `/etc/kontiner/master.env` and
   `/etc/kontiner/master-worker.env`, then starts
   `kontiner-control-plane.target` (the master API on port 9433 and
   `master-worker-node` for system Boxes such as monitoring and the Vault operator).
6. Creates an admin user (`/etc/kontiner/admin`) and a root context
   (`/etc/kontiner/admin-context.json`). The user who ran `sudo` gets a copy of
   the credentials in `~/.kontiner/credentials/master` and a `master` context,
   so `kt get nodes` works right away without `sudo`.
7. Prints a summary: the API address, the names in the certificate, a
   **ready-to-copy command for installing a worker node** (a one-time token
   valid for 1 hour, the CA fingerprint, and the master version), and how to use
   `kt` from another machine.

### Options

Every option may be left out; set one only when the default does not fit.

| Option | Default | Purpose |
| --- | --- | --- |
| `--address IPv4` | the host's private IPv4 (asked for when there are several) | The address workers and clients use. An already installed master keeps its address. |
| `--advertise NAME,...` | (none) | Extra DNS names or IPs in the API certificate, for example `kontiner.lab.example`. The certificate is reissued when the master restarts. |
| `--worker-data-dir DIR` | `/var/lib/kontiner-system-worker` | The system worker's data directory, for example your own Btrfs mount. |
| `--btrfs-image SIZE` | `30G` | Size of the Btrfs image when the data directory is not on Btrfs yet (`512M`, `50G`, `1T`). |
| `--no-btrfs-image` | | Don't create an image; fail if the data directory is not on Btrfs. |
| `--no-firewall` | | Leave ufw untouched. |
| `--version vX.Y.Z` | latest release | A specific version. Use the installer from the same tag: `releases/download/vX.Y.Z/install.sh`. |

An example with every value set explicitly:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/install.sh | \
  sudo sh -s -- master --address 10.0.0.5 --advertise kontiner.lab.example \
  --worker-data-dir /mnt/btrfs/kontiner-system-worker --no-btrfs-image --version vX.Y.Z
```

A Btrfs image is fine for labs and single hosts. In production, use a real
Btrfs disk or partition and point `--worker-data-dir` at it. The directory the
image is mounted on must be empty.

Running the installer again is safe: the existing address, port, data, and
identities are reused, the binary and units are updated, and the services are
restarted. To install from source without the installer, see [Install from source](install-from-source.md).

If the host no longer has the installed address, for example a laptop that
joined another network, the master cannot start ("bind: cannot assign requested
address"). Run the installer again: it moves the master to a new address, given
with `--address` or picked as on a first install (without a terminal it stops
and asks for `--address`). It updates `master.env` and `master-worker.env`, keeps
the port and the extra certificate names, and the master issues a new
certificate when it restarts. Workers on other hosts still dial the old address:
set `server` in `cluster.json` in each worker's data directory to the new URL,
then restart `kontiner-worker`.

### Manage the services

```sh
sudo systemctl restart kontiner-control-plane.target  # master and system worker
sudo systemctl restart kontiner-master                # master only
sudo systemctl stop kontiner-control-plane.target     # stop both
sudo journalctl -u kontiner-master -u kontiner-master-worker -n 50 --no-pager
```

Configuration lives in `/etc/kontiner/master.env` (`KONTINER_MASTER_LISTEN`,
`KONTINER_MASTER_ADVERTISE`, `KONTINER_MASTER_EXTRA_ARGS`) and
`/etc/kontiner/master-worker.env`. Restart the target after changing them.
The Box controller runs in the master process: `--controller-workers` (default
8) sets how many Boxes are reconciled in parallel, and `--reconcile-interval`
(default 2s) sets how often rollouts are checked; add them through
`KONTINER_MASTER_EXTRA_ARGS`. The API uses TLS 1.3 and client certificates from
the cluster CA.

To remove the master, see [Uninstall](../README.md#uninstall).

## Issue identities and worker tokens

The installer already created one admin identity and one join token. From the
master host, create a new token for each further worker, or an identity for
another operator:

```sh
master_dir=/var/lib/kontiner-master
sudo -u kontiner-master kt node token create --ttl 1h --data-dir "$master_dir"
sudo kt master user create alice --role operator --data-dir "$master_dir" --out ./alice
sudo chown -R "$USER" ./alice
```

Tokens are single-use, for a [worker node](setup-worker.md). The token store
(`master/tokens.json`) keeps the owner of the data directory even when you
create a token as root, so the master can still read it. Copy the `alice`
directory to the operator's machine, then install the CLI with
`install.sh --server https://ADDRESS:9433 --credentials ./alice`
([Install the CLI](../README.md#3-install-the-cli)). For CI, create a separate
identity with `--role deployer --box NAME`. For Prometheus, use `--role monitoring`.
Deployer identities are valid for 30 days by default and other roles for 1
year. Use `--valid-for` to change that.

## Verify

```sh
kt get nodes          # master-worker-node shows as Ready after a heartbeat
```

The scheduler reserves `master-worker-node` for system Boxes (`monitoring` and
the `plugin-*` Boxes). Application workloads need a regular worker. When
upgrading a cluster, reapply stateless system Boxes to move their placement to
the system worker. For stateful system Boxes such as monitoring, move or
restore their volumes to the system worker before the rollout. The scheduler
keeps the placement limits while the system worker is offline.

### Single-host demo

`SYSTEM_WORKER=1 scripts/setup-demo.sh up` sets up the master and
`master-worker-node` automatically, without installing systemd units. A new
demo with `MONITORING=1` or `VAULT_DEMO=1` picks the system worker if no
application add-on is selected. A combined demo on one host uses a shared
worker with `SYSTEM_WORKER=0`.

The script reuses the identity in `WORKER_DIR` when it resumes a demo. To try
another mode without deleting the old state, choose a new `DEMO_DIR` and
`WORKER_DIR` after stopping the old demo. For a layout with a separate system
worker and worker node, run a [worker node](setup-worker.md) on another host.

## CLI access from outside the network (public IP, no DNS)

By default the API only listens on the private network (`--listen`). To let
operators or CI outside the master's network run `kt get nodes` and
`kt apply`, enable a separate public listener on the master's static public
IP. This listener is off until you configure it.

| | Private listener (`--listen`) | Public listener (`--public-listen`) |
|---|---|---|
| Server certificate | `pki/api.crt`, names from `--advertise` | `pki/api-public.crt`, the public IP only |
| Client certificate | requested (new workers may enroll with a token) | required during the TLS 1.3 handshake |
| Roles | all | `operator` and `deployer` only |
| Client certificate lifetime | up to 1 year | at most 720 hours (`--public-max-cert-lifetime`) |
| Routes | all | `GET /nodes`, `POST /apply`, read Boxes, read/wait for operations |

Worker enrollment, token and certificate issuance, worker routes, metrics,
secrets, cordon/drain/fence, and restore exist only on the private network.
etcd never listens on the network (a local Unix socket). Every mutation and
every rejection on the public listener is logged in the master journal
(`audit: public …`, with the identity, certificate serial, source IP, method,
path, and status; no headers, bodies, or credentials).

### 1. Firewall and NAT

Open the public port only to an allowlist of operators/CI. An example with
nftables (master public IP `203.0.113.10`, public port `9443`, operators from
`198.51.100.0/24`):

```sh
nft add table inet kontiner
nft add chain inet kontiner input '{ type filter hook input priority 0; }'
nft add rule inet kontiner input tcp dport 9443 ip saddr 198.51.100.0/24 accept
nft add rule inet kontiner input tcp dport 9443 drop
```

With ufw: `ufw allow from 198.51.100.0/24 to any port 9443 proto tcp`, and make
sure there is no other `allow 9443` rule. In the cloud, use a security group
with the same source. If the master is behind NAT, forward only the public port
(`9443`) to the master. Don't forward the private port `9433`, the metrics
port, or the etcd port. The private port `9433` stays on the worker network
only. The public port on the NAT may differ from the listener port (for example
public `8443` → master `9443`); clients use the port seen from outside.

### 2. Enable the public listener

Add this to `/etc/kontiner/master.env`, then restart the master:

```sh
KONTINER_MASTER_EXTRA_ARGS=--public-listen :9443 --public-address 203.0.113.10
```

```sh
sudo systemctl restart kontiner-master.service
journalctl -u kontiner-master.service | grep 'public API listening'
```

`--public-address` must be an IP (IPv4 or IPv6) exactly matching the address
clients use: it becomes the IP SAN of the public server certificate. If the
public IP changes, change this value; a new certificate is issued at start. The
master never follows redirects or uses DNS for this listener.

### 3. Short-lived, per-operator identities

Issue them on the master host (the private admin path), one identity per
person or pipeline, valid for at most 720 hours:

```sh
sudo /usr/local/bin/kt master user create alice --role operator --valid-for 168h \
  --data-dir "$master_dir" --out /root/alice
```

Send `client.crt`, `client.key`, and `ca.crt` to the operator over a trusted
channel (not open email or chat). `ca.crt` is the client's only root of trust:
never fetch it from a server you have not verified. On the operator's machine:

```sh
mkdir -p -m 0700 ~/.kontiner/remote
# copy client.crt, client.key, ca.crt into ~/.kontiner/remote
chmod 600 ~/.kontiner/remote/client.key
kt context add remote --server https://203.0.113.10:9443 --credentials ~/.kontiner/remote --use
kt get nodes
kt apply -f box.yaml --wait
```

The client rejects `http://`, rejects redirects, verifies the server only with
`ca.crt` and the IP in the URL (there is no skip-verify option), and rejects a
`client.key` readable by the group or other users.

### 4. Rotation and revocation

```sh
# replace alice's certificate: every old certificate is revoked, a new one is issued
sudo /usr/local/bin/kt master user rotate alice --role operator --valid-for 168h \
  --data-dir "$master_dir" --out /root/alice
# lost laptop: revoke every certificate issued to alice
sudo /usr/local/bin/kt master user revoke alice --reason "lost laptop" --data-dir "$master_dir"
# revoke a single certificate
sudo /usr/local/bin/kt master user revoke --cert /path/client.crt --data-dir "$master_dir"
sudo /usr/local/bin/kt master user revoked --data-dir "$master_dir"
```

Revocation takes effect on every listener (private and public) within ~2
seconds, whether or not the master is running. If the revocation list cannot
be read, the API rejects every identity (503) until it can be read again.
Per-certificate revocation records are removed automatically once the
certificate has expired. Routine rotation: reissue before `--valid-for` runs
out, for example weekly.

## Backup and recovery

For daily copies of the state, its keys, and the volumes in a bucket, use [`kt backup`](backup.md). This section describes the state backup underneath.

Control plane state (nodes, operations, Box revisions, assignments) is stored in etcd. Only one master process can open the embedded etcd directory at a time. Use the data directory and service account that match the unit.

- **Automatic migration.** Earlier master versions stored state in `master/state.json`. On the first start with this version, that file's contents are moved into etcd with the same control plane epoch, so workers keep running without a resync. The file is then renamed to `state.json.moved-to-etcd`. If the migration is interrupted, the next start repeats it. Migration is refused while an old master version is still running on the same directory.
- **Embedded etcd access.** etcd opens no TCP port. It only listens on the Unix socket `master/etcd.sock` (mode 0600, in a 0700 directory), so only the master account and root can connect. `kt master backup` uses that socket while the master is running. etcd logs to `master/etcd.log`.
- **The backup format** is unchanged (a JSON snapshot with a checksum). `kt master restore` only runs while the master is stopped, and always raises the epoch. For external etcd, pass the same `--etcd-*` flags to `backup` and `restore`, and stop every master before restoring.

```sh
sudo install -d -m 0700 -o kontiner-master -g kontiner-master /var/backups/kontiner-master
backup=/var/backups/kontiner-master/state-$(date +%F).json
sudo -u kontiner-master /usr/local/bin/kt master backup --data-dir /var/lib/kontiner-master \
  --out "$backup"
# When recovering, set backup to the path of the file you want to restore.
sudo systemctl stop kontiner-master
sudo -u kontiner-master /usr/local/bin/kt master restore --data-dir /var/lib/kontiner-master \
  --from "$backup"
sudo systemctl start kontiner-master
kt restore status      # the post-restore hold (see below)
```

- Backups verify the checksum and are written with mode 0600.
- Restore verifies the checksum before replacing the state.
- Restore always raises the control plane epoch above both the snapshot's epoch and the replaced state's, so assignments from before the restore can be recognized as stale.
- Workers receive the control plane epoch together with their assignment list and send it back with every heartbeat and instance report. After a restore, reports with the old epoch are rejected (409 `stale_epoch`). The worker then fetches its assignment list again in the same sync round: instances assigned after the backup are stopped, instances from the restored state are started, and the next reports are accepted again. The worker log records `control plane restored (epoch A -> B)`.
- **Agent checks.** Before replacing the state, restore checks every worker recorded in the backup (that has ever run and is not fenced): its version must be compatible with the master, and its agent must support the restore hold (the `restore-hold` feature, reported by the agent in its heartbeat). If not, the restore is refused with a list of those nodes. Upgrade those workers, or stop and fence them, then try again; `--force` skips the check when the operator has made sure. During the hold, the master sends no volume-backed assignments to agents without that feature.
- **The post-restore hold.** The restored state can be older than the cluster: volumes moved after the backup are recorded on their old node, and instances created after the backup are unknown. So restore places a hold. During the hold:
  - controllers place no new volume-backed instances (the reason shows in `kt describe box`);
  - workers start no volume-backed instance that is not already running there, and delete no volume copies (move cleanup is postponed);
  - stateless workloads run as usual.

  Each worker confirms once it is in line: no instance missing from the restored state is still running or holding a volume, and the worker reports the volume copies it holds. The hold lifts automatically once every unfenced node has confirmed and its copies match the restored state. `kt restore status` shows the nodes being waited on and any conflicts, for example a volume copy on two nodes, or a copy on a node other than the recorded owner. Resolve conflicts (keep the newest copy, delete the others), fence nodes that are gone so they are not waited on, or release the hold with `kt restore release --force` after checking.
- Keep separate backups of the CA (`master/pki`), enrollment tokens (`master/tokens.json`), and the Secret encryption key (`master/secrets.key`, if present).

Schedule backups of etcd, Vault, and the registry separately. Test control plane restores in isolation. See the recovery section in [DESIGN.md](../DESIGN.md).

## HA (optional)

For high availability, use three etcd members, controllers with leader election, and a stable API endpoint in front of several masters. Start with a single master for the MVP.
