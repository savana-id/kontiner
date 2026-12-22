# Worker node setup

**Status**
- ✅ `worker preflight`, `node join`, `worker run` in connected mode (heartbeat, receiving assignments, reporting instance status, fencing), and standalone mode (Boxes from `<data-dir>/boxes`).
- ✅ Container executor (runc): pulls images by digest, ephemeral rootfs, named volumes, user namespaces, readiness, logs, graceful stop, and cleanup after an agent restart. The real runc/Btrfs smoke tests have not been run yet (see below).
- Not yet: mounting Kontiner Secrets and init profiles. Workloads that use them are reported `Failed` with a clear reason. Syncing from Vault is planned through a separate plugin.
- ✅ `kt node cordon|uncordon|drain|fence|unfence` (see [Node operations](#node-operations)).
- ✅ `kt describe node NAME` (status, capacity, and the instances on the node).
- Not yet: `label`, and moving volumes through the API/CLI (KON-2.5).

A worker runs the runtime: it pulls images, prepares the rootfs, sets up namespaces and cgroups, mounts volumes, runs init, and reports status to the master. The NGINX ingress role can be combined with a worker node in an early cluster.

## Prerequisites

- A Linux amd64/arm64 host with systemd and cgroup v2 with a delegated subtree.
- `runc`, `btrfs-progs`, `iproute2`, `nftables`, and `util-linux` (`nsenter`), plus `net.ipv4.ip_forward=1`. The installer installs `btrfs-progs` with `apt-get` or `dnf` when the `btrfs` tool is missing.
- Btrfs for volume subvolumes and snapshots (the installer creates a Btrfs image if there is none).
- Consistent UID/GID ranges across workers so volumes can move.
- Connectivity to the master API and the registry.
- Connectivity between workers for the instance network (`10.88.0.0/16`).
  Workers on the same local network are routed to each other directly. Workers
  behind a router (on different subnets) are connected with an IP-in-IP tunnel
  (`tunl0`, the `ipip` kernel module). Routers and firewalls in between must
  pass IP protocol 4 between the worker addresses, without NAT. An nftables
  example: `ip saddr <other worker> meta l4proto 4 accept`. For ufw on the
  hosts themselves, see [Host firewall](networking.md#host-firewall).

## Install a worker node

On the worker host, run the command printed by the master installer. It looks like this:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/install.sh | \
  sudo env KONTINER_JOIN_TOKEN=TOKEN sh -s -- worker --server https://10.0.0.5:9433 --ca-sha256 sha256:CA_FINGERPRINT --version vX.Y.Z
```

The installer and `--version` are pinned to the master's version, because a
worker must never be newer than the master. A token is good for one join and
for 1 hour; for the next worker,
[issue a new token](setup-master.md#issue-identities-and-worker-tokens) on the
master and replace `TOKEN`. Without `KONTINER_JOIN_TOKEN`, the installer asks
for the token on the terminal.

The installer then:

1. Downloads `kt` and the units from the same tag, then verifies their SHA-256.
2. Makes sure `/var/lib/kontiner` is on Btrfs. If it is not, it creates a
   sparse 30G Btrfs image at `/var/lib/kontiner.img`, records it in
   `/etc/fstab`, and mounts it.
3. If ufw is active, opens DNS and forwarding on `kontiner0` and IP-in-IP
   between nodes. Then runs the preflight.
4. Enrolls over TLS with the pinned CA: the worker creates its own key and only
   sends a CSR ([enrollment details](#enrollment-details)).
5. Writes `/etc/kontiner/worker.env` and starts `kontiner-worker.service`.

### Options

| Option | Default | Purpose |
| --- | --- | --- |
| `--server URL` | (required on the first join) | The master API URL, `https://ADDRESS:9433`. |
| `--ca-sha256 sha256:...` | (required on the first join) | The cluster CA fingerprint from the master's output. |
| `--name NODE` | the worker's hostname | Node name (lowercase letters, digits, `-`, `.`). |
| `--worker-data-dir DIR` | `/var/lib/kontiner` | The worker data directory, for example your own Btrfs mount. |
| `--btrfs-image SIZE` | `30G` | Size of the Btrfs image when the data directory is not on Btrfs yet. If `mkfs.btrfs` is missing, the installer installs `btrfs-progs` with `apt-get` or `dnf`. |
| `--no-btrfs-image` | | Don't create an image; fail if the data directory is not on Btrfs. |

The image size is not fixed: [resize it later](#resize-the-btrfs-image) without reinstalling.
| `--open-nodeports` | | Also open the NodePort range `30000-32767/tcp` in ufw. |
| `--no-firewall` | | Leave ufw untouched (see [Host firewall](networking.md#host-firewall)). |
| `--version vX.Y.Z` | latest release | Match the master's version (`kt version` on the master). |

Running the installer again on a directory that has already joined reuses the
stored identity and master URL, updates the binary and units, then restarts the
service; `--server`, `--ca-sha256`, and a token are no longer needed. To install
from source without the installer, see [Install from source](install-from-source.md).

### Manage the service

```sh
sudo systemctl restart kontiner-worker
sudo journalctl -u kontiner-worker -n 50 --no-pager
```

Configuration lives in `/etc/kontiner/worker.env`:

```ini
KONTINER_WORKER_DATA_DIR=/var/lib/kontiner
KONTINER_WORKER_ADVERTISE=10.0.0.12        # empty: the local IP used to reach the master
KONTINER_WORKER_METRICS_LISTEN=10.0.0.12:9108   # optional, bind to a private address
```

When it starts again, the worker cleans up leftover runtime instances and
reconciles its workloads; plan for a service gap if a workload has only one
replica. To remove a worker, run `kt node drain NODE` from the master, then
[uninstall](../README.md#uninstall).

## Preflight

The installer runs the preflight before joining. To check a host by hand:

```sh
sudo kt worker preflight --data-dir /var/lib/kontiner
```

The preflight checks systemd, cgroup v2, runc, Btrfs, networking, and the host
firewall. Fix every `FAIL`; the installer stops before joining if the preflight
fails. A `WARN` from the `firewall` check means ufw is active but a rule
Kontiner needs is missing; it prints the command that adds it.

### Standalone mode (without a master)

A worker that has not joined (or that runs with `--standalone`) runs Boxes from local manifest files:

```sh
sudo mkdir -p /var/lib/kontiner/boxes
sudo cp hello.yaml /var/lib/kontiner/boxes/
sudo kt worker run          # --boxes DIR for another directory
```

- **Desired state.** Each `*.yaml`/`*.yml` in `<data-dir>/boxes` is one Box. Adding, changing, or deleting a file takes effect within 2 seconds.
- **Replicas.** Each workload is kept at its replica count. Changing only `replicas` does not replace running instances.
- **Spec changes.** The old instance is stopped first, then the new one starts (there is no surge in standalone mode; safe for single-writer volumes).
- **Failures.** An instance that exits or fails to start is replaced with a new ID, with a backoff of 1s, 2s, 4s, … up to 1 minute. The backoff resets once the instance is ready. A replacement for a volume-backed workload waits for the volume to be released.
- **Invalid files.** The error is logged and the last valid version keeps running. A Box with the same name in two files: the second file is ignored.
- **Deleted.** The workload is stopped, then forgotten once its volumes are released.
- **Limits.** Services and Ingresses need a master and are ignored. Images are pulled by tag from a registry (see pull credentials below). A restarted agent cleans up old containers, then starts new instances.

## Enrollment details

The installer runs `kt node join`. The manual steps are in
[Install from source](install-from-source.md#5-worker-node). These rules apply:

- **Trusting the master.** A worker trusts the master only through a pinned CA: `--ca-sha256` (the fingerprint from `node token create`) or `--ca-file` (a copy of `ca.crt`). One of them is required. Get the fingerprint or CA file through a trusted operator channel, not from the server being joined. If the server does not present that CA, the join is refused before the token is sent.
- **Endpoint identity.** The server certificate must be valid for the name or IP in `--server` (in both modes, including when the master is addressed by IP). A certificate from the right CA but for another endpoint is refused before the token is sent.
- **Form of `--server`.** Only `https://host[:port]`, with no user, path, query, or fragment. Redirects are never followed, either while joining or in connected mode.
- **Node name.** Lowercase letters, digits, `-`, and `.` (RFC 1123, at most 253 characters). Default: the hostname in lowercase. Invalid names are rejected on the worker and on the master.
- **Private key.** The worker creates its own key and only sends a CSR. The key never leaves the worker.
- **Certificate checks.** The certificate it receives is checked: same CA, worker role, this node's name, and it matches the key.
- **Stored files.** The identity is in `<data-dir>/pki/current`, the master address in `<data-dir>/cluster.json` (0600). A second join is refused.
- **Capacity.** Defaults to every CPU and `MemTotal` minus 512Mi. Change it with `--cpu` and `--memory`.
- **Interrupted join.** If the connection drops or the response is lost, run the same `node join` command again with the same token.
  - The key saved before the first attempt (`pki/pending-<sha256 of node name>.key`, 0600; the file name uses a digest because a node name can be 253 bytes) is reused, and the master re-signs for the same token, node name, and key.
  - This only works until the token expires and before the node first reports.
  - Only one `node join` per data dir at a time (`pki/join.lock`). A second join is refused before it touches the pending key, so it cannot replace a key the master has already bound to the token.
- **Lost pending key** (an interrupted join, then `pki/` was deleted or the data dir recreated). A retry with the same token is refused because the master bound the token to the lost key. Operator recovery:
  1. `kt get nodes`: the old node must be `NotReady` with LAST HEARTBEAT `never`. If that node **has** reported, this is not an interrupted join. The node has a working identity, so treat it as a lost worker (fencing, KON-2.6) and do not rejoin it.
  2. `kt describe box NAME` for every Box: make sure there are no instances on the old node. A node that has never reported gets no new instances (the scheduler only uses nodes that reported in the last 30 seconds).
  3. On the worker: make sure there is no `cluster.json`, then issue a new token and join with a **new name**. Nobody can use the old certificate, because its key is gone.
  4. The old registration stays recorded as `NotReady`. An admin command to remove it (`reset-join`/delete node) will follow once the fencing and recovery procedures are tested.
- **Lowercase node names (lab).** A worker that joined before name validation with an uppercase name keeps running, but rejoining with that name is refused. Re-enrolling with a lowercase name:
  - **Only for nodes without assignments.** Check `kt describe box` for every Box. The master still counts instances on the old node, and volumes owned by the old node stay bound to that name. Empty the node first with `kt node drain` (volume-backed instances stay until volume moves arrive in KON-2.5); do not re-enroll a node that still has volume-backed instances.
  - Steps: stop `worker run` on the old node; move `<data-dir>/cluster.json` and `<data-dir>/pki` to a backup; issue a new token; `node join --name <lowercase-name>`; run `worker run`. On start, the agent cleans up leftover containers. The old registration stays `NotReady` and gets no instances.
- **Tokens** are single-use. They can also be passed through the `KONTINER_JOIN_TOKEN` env var, so they don't show up in the process list.

## Connected worker behavior

`worker run` in connected mode:
- **Sync.** Every `--sync-interval` (default 2s), the agent sends a heartbeat (version, address, disk), fetches its assignments, runs them, and reports instance status. It also syncs right after a change on the master (it long-polls `GET /api/v1/nodes/NAME/changes`) or when a local instance starts, becomes ready, or exits, so the interval only bounds the delay when a wake-up is missed.
- **Address.** `--advertise` is the address the ingress uses to reach the node. Default: the local IP used to reach the master.
- **Master unreachable.** Running instances keep running.
- **Node fenced.** Every instance is stopped, because the master may already be running them elsewhere.
- **Unlisted instances.** Instances no longer listed in the assignments are stopped.
- **Btrfs.** `--allow-non-btrfs` is for labs or development only. It allows a data dir on a filesystem other than Btrfs. Volumes become plain directories: no snapshots and no moves.

Running containers:
- **Images.** Pulled from a private registry over HTTPS only, by digest. The platform and every layer digest (compressed and diff ID) are checked before an image is used. Image references must name the registry host. Layers are extracted without escaping the rootfs (`..` paths, symlinks, hard links), OCI whiteouts are applied, and device nodes are skipped.
- **Pull credentials.** Two sources, tried in this order:
  1. The Workload's `imagePullSecrets` (Box Secrets sent by the master to the assigned node only; see [deploy-box.md](deploy-box.md#images-from-a-private-registry)).
  2. The node's own `<data-dir>/registry-auth.json` (must be 0600; only the worker's pull credentials, never CI push credentials). Manage it with:

     ```sh
     printf %s "$TOKEN" | sudo kt worker registry-login ghcr.io --username deploy-bot --password-stdin
     sudo kt worker registry-list            # hosts and user names, never passwords
     sudo kt worker registry-logout ghcr.io
     ```

     Or write it yourself, in Kontiner's format or as a Docker `config.json` with inline `auths` (credential helpers are not supported):

     ```json
     {"registries": {"registry.lab.example": {"username": "worker", "password": "..."}}}
     ```

     The agent reads the file again on every pull, so changes take effect without a restart. `docker.io` and `index.docker.io` are the same host.

  The registry's private CA (when it is not a public CA) goes in `<data-dir>/registry-ca.pem`.
- **Isolation.** PID, mount, UTS, IPC, network, cgroup, and user namespaces. Every capability is dropped, `no_new_privs`, seccomp (a denylist of dangerous syscalls), and sensitive `/proc` and `/sys` paths are masked. The user comes from the image's `USER`.
- **User namespaces.** On by default (`--userns=false` turns them off): container UID/GID 0–65535 = host 100000–165535 on every worker, so volume file owners stay the same across moves. The data dir, `instances/`, and `volumes/` are made traversable (mode 0711, contents not readable) so the namespace root can reach the rootfs and volumes.
- **Resources.** Memory is limited by `limits.memory`, or by `requests.memory` when no limit is set. CPU is limited only when `limits.cpu` is set. PIDs default to 4096 (`limits.pids`). cgroups live in `/sys/fs/cgroup/kontiner/<instance>`.
- **Volumes.** Created on first use, with the owner and mode of the image's directory at the mount path. Single writer: a second instance is refused while the volume is held. The reservation is released only once runc no longer knows the container.
- **Readiness.** Without a probe: ready as soon as the process runs. With an HTTP probe: checked from inside the container's network namespace (`127.0.0.1:<port>`).
- **Stop.** SIGTERM, then SIGKILL after 10 seconds. `VolumesUnmounted` is reported only after the container is gone, the volumes are released, and the rootfs is removed. If cleanup fails, the volumes are still reported as mounted and cleanup is retried.
- **Logs.** stdout/stderr go to `<data-dir>/instances/<instance>/logs` (a rotating buffer).

### A private registry on the worker

The registry runs as a *bootstrap container*: managed directly by the agent, in standalone or connected mode, without a master. This container is separate from workloads: it has its own instance directory, runc state, and cgroup (`/kontiner-bootstrap`), so master assignments never see or stop it.

1. **The registry image from a file.** The registry does not exist yet, so its image cannot be pulled from itself. Copy the image to the worker as an OCI layout or a `docker save` archive, then import it into the local cache:

   ```sh
   skopeo copy docker://docker.io/library/registry:3 oci:/tmp/registry-oci   # on a machine with access
   sudo kt image import /tmp/registry-oci                               # prints sha256:...
   ```

   Image layers are verified as on a pull. For an OCI layout, the printed digest equals the digest in the source registry.

2. **Configuration.** The image is pinned by digest, so the registry starts from the cache without network:

   ```sh
   sudo kt registry init --image docker.io/library/registry@sha256:... \
     --cert /etc/kontiner/registry.pem --key /etc/kontiner/registry-key.pem --listen :5000
   ```

   This writes `<data-dir>/bootstrap/kontiner-registry.yaml` (the registry Box with the `kontiner-registry-data` volume at `/var/lib/registry`) and `<data-dir>/registry/front.json`.

3. **Credentials.** The `push` role (CI: read and write) and the `pull` role (workers: read only). The random secret is shown once and stored as a SHA-256 hash. Changes take effect without a restart.

   ```sh
   sudo kt registry user add ci --role push
   sudo kt registry user add worker-a --role pull
   sudo kt registry user list        # also: rotate NAME, remove NAME
   ```

4. **Restart the agent** (`kt worker run`).

How it works:

- **Not published.** The registry container has its own network namespace and opens no port on the host. The only way in is the HTTPS front in the agent, which forwards to `127.0.0.1:5000` inside the container's namespace.
- **Front.** The front serves only `/v2/` over HTTPS. Every request needs Basic auth. The `pull` role may only GET/HEAD (anything else gets 403 `DENIED`). Credentials are not forwarded to the registry. Every write is logged in the agent log. The certificate is reloaded when its file changes; a broken new certificate is ignored. If the registry is not ready yet, the front answers 503 with `Retry-After`.
- **Other workers** use `pull` credentials in `registry-auth.json` (see above) and the front certificate's CA in `registry-ca.pem` when the CA is private.
- **Agent restart.** Leftover containers are removed, volumes released, the rootfs removed, and instances reported `Failed` so the master replaces them.

Real runc smoke test (root, runc, a data dir on Btrfs):

```sh
sudo KONTINER_RUNC_SMOKE=1 KONTINER_SMOKE_DIR=/mnt/btrfs/smoke \
  go test ./internal/executor -run 'TestRuncSmoke|TestStandaloneSmoke|TestRegistrySmoke|TestLifecycleSmoke' -v
```

`TestLifecycleSmoke` is the KON-1.7 acceptance test: an instance is not ready while its probe fails and becomes ready once the probe passes; a process killed with SIGKILL is recorded as `killed by SIGKILL`; a process that exits with code 7 is recorded as `exited with code 7`, and its stdout/stderr logs stay readable (also after the instance is forgotten); after a failure or an agent restart (a new executor on the same directory while the container is still running), no runc container, rootfs, cgroup, or volume reservation is left, and the volume can be used by a new instance right away.

`TestRegistrySmoke` is the KON-1.3 acceptance test: the registry image is imported from a file (its reference names a host that does not exist), runs as a bootstrap container without a master, CI pushes with push credentials, a worker pulls with pull credentials, pull credentials cannot push, and blobs are stored on the registry volume. The registry in this test is a small stand-in built on go-containerregistry (`internal/executor/testdata/registryapp`), because the test cannot download the Distribution image.

`TestStandaloneSmoke` is the KON-1.2 acceptance test: without a master, a Box in the boxes directory runs as a real OCI container, becomes ready, keeps its volume data when the spec changes, and stops when the file is deleted.

## Verify

From a host with an operator context:

```sh
kt get nodes
kt describe node worker-a
```

The node must show `Ready`: it reported within the last 30 seconds and is not fenced, cordoned, drained, or under disk pressure. A node that has never reported or has stopped reporting shows `NotReady` and gets no new instances.

## Resize the Btrfs image

The image the installer creates (`/var/lib/kontiner.img`, or
`/var/lib/kontiner-system-worker.img` on the master host) is a sparse file
mounted through a loop device. It only takes host disk space for the data
written to it, so the size is a ceiling, and the host disk must have room for
it to fill. Check how full it is:

```sh
sudo btrfs filesystem usage -T /var/lib/kontiner
```

**Grow it** while the worker runs: instances keep running.

```sh
sudo truncate -s 60G /var/lib/kontiner.img                         # the new size, never smaller
sudo losetup -c "$(findmnt -no SOURCE /var/lib/kontiner)"           # the loop device sees the new size
sudo btrfs filesystem resize max /var/lib/kontiner                  # Btrfs takes it
```

**Shrink it** in the opposite order, filesystem first, and only to a size above
what is used: Btrfs moves data out of the end, which takes a while on a
full image.

```sh
sudo btrfs filesystem resize 40G /var/lib/kontiner                  # fails if the data does not fit
sudo truncate -s 40G /var/lib/kontiner.img                          # never smaller than the filesystem
sudo losetup -c "$(findmnt -no SOURCE /var/lib/kontiner)"
```

Running `truncate` to a size smaller than the filesystem destroys data: check
the size `btrfs filesystem resize` reported first. Take a snapshot or backup of
important volumes before a shrink.

**Move to a real disk** without stopping the worker: add the disk to the same
filesystem, then remove the image from it. Btrfs copies the data across.

```sh
sudo btrfs device add /dev/sdb /var/lib/kontiner
sudo btrfs device remove "$(findmnt -no SOURCE /var/lib/kontiner)" /var/lib/kontiner
```

Then replace the image's line in `/etc/fstab` with the disk (`UUID=... /var/lib/kontiner btrfs defaults 0 0`, the UUID from `sudo blkid /dev/sdb`) and delete the image file.

## Node operations

Every command uses an operator identity.

| Command | Effect |
| --- | --- |
| `kt node cordon worker-a` | Stop new placements; running instances stay up. |
| `kt node drain worker-a [--wait]` | Cordon, then run a converge operation for every Box with instances on the node. Stateless replicas are replaced on other nodes (the replacement becomes ready first, per `maxSurge`/`maxUnavailable`) before the old ones stop. Volume-backed instances stay on the node with their data and show as *blocked* until volume moves are available (KON-2.5). `--wait` waits until only blocked instances are left. |
| `kt node uncordon worker-a` | Return the node to the pool: clear cordon and drain. A fenced node stays unscheduled until it is unfenced. |
| `kt node fence worker-a` | Isolate a node suspected of failing: the fence epoch goes up so the node's reports and requests are rejected, and the agent stops every instance as soon as it reconnects. The instances and volumes the node holds are recorded. Stateless replicas are replaced on other nodes at once; volume-backed instances are **not**, because a partitioned node may still be writing. |
| `kt node unfence worker-a --method stop\|power\|storage --all` | Lift the fence with proof that every recorded instance has stopped and every volume is unmounted (`stop`: stopped by the agent/operator, `power`: the host was powered off, `storage`: the storage was detached). `--all` states that the proof covers the whole list recorded at fence time; or name `--instances` and `--volumes`. Incomplete proof is rejected. The node stays cordoned; uncordon it once it is confirmed healthy. Accepted proof releases the volumes for replacement instances. |

Fencing is not automatic: a missing heartbeat only stops new placements on that node (the node is no longer considered live) and, after 30 seconds, new traffic to its instances: NodePorts, Ingresses, and internal names use the workload's ready instances on other nodes until the node reports again. A workload with no ready instance elsewhere keeps its addresses. Nothing is replaced yet, because the node may still be running. The operator decides to fence, then provides proof of stop before volume-backed workloads are taken over. Every drain, fence, and unfence is logged in the master log with the caller's identity (`audit: ...`).

Upgrade workers one node at a time: cordon, drain, upgrade, then return the node to the pool once spare capacity is confirmed. See [rolling upgrades](upgrade.md).
