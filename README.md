# Kontiner

**Multi-tenant ready container orchestration for Linux.** Kontiner runs OCI
containers on your own servers, from a single host to a small cluster, with one
static binary (`kt`).

[**Latest release**](https://github.com/savana-id/kontiner/releases/latest)

- **Isolated tenants.** Each application lives in a *Box*. A Box is a network
  boundary: instances only reach instances of their own Box, and internal DNS
  only answers names inside it.
- **Scoped access.** Operator, deployer, and monitoring roles with mTLS client
  certificates. A deployer identity is limited to the Boxes it may use, so each
  team's CI can deploy only its own application.
- **Safe rollouts.** Every apply is a versioned Box revision with readiness
  checks, surge/unavailable limits, automatic restore on failure, and one-command
  rollback. [`kt rollout restart`](docs/deploy-box.md#6-restart-rollback-and-delete)
  and `kt delete instance` replace instances with the same rolling rules.
- **Configs and Secrets.** [Configs](docs/deploy-box.md#configs-editable-config-outside-the-manifest)
  edited outside the manifest, Secrets as files or as environment variables
  ([`secretEnvFrom`](docs/deploy-box.md#secrets-as-environment-variables)),
  optionally synced from Vault (`ExternalSecret`, `ExternalConfig`). Changing a
  Config or Secret rolls out the workloads that use it.
- **Stateful workloads.** Named Btrfs volumes with a single writer, fencing, and
  proof of stop before another node takes over.
- **Backups.** [`kt backup`](docs/backup.md) copies every volume and the master's
  state to an S3-compatible bucket each day, encrypted, while applications keep
  running.
- **One-command upgrades.** [`sudo kt upgrade`](docs/upgrade.md) on each host, the
  master first.
- **Batteries included.** Internal DNS, NodePort Services, Traefik Ingress with
  TLS, CronJobs, a private registry, [pulls from private registries](docs/private-registry.md) (ghcr.io, Docker Hub) with `imagePullSecrets`, [`kt logs`/`kt exec -it`/`kt port-forward`](docs/deploy-box.md#5-debug-an-instance), Prometheus/Loki/Grafana
  with `kt setup monitoring` and [dashboards](docs/observability.md) for every Box, workload, and instance, and a GitHub Action for deploys.
- **Extensible.** [Plugins](plugins/README.md) add their own [kinds](docs/plugin-kinds.md)
  of Box member, and the [Go SDK](docs/sdk.md) drives the API from your own tools.
- **Works across subnets.** Workers on the same LAN are routed directly;
  workers behind a router are joined with IP-in-IP.

See the [design](DESIGN.md), the [operator guide](docs/README.md), and the [task list](tasks.md).

## Architecture

An example cluster with two nodes: the master host, which also runs the system
worker, and one worker for applications.

![Kontiner architecture: the control plane (API server, etcd, controllers, scheduler, Ingress routes) on the master host, and a data plane of two nodes. Node 1 is master-worker-node with Traefik and monitoring; Node 2 runs the application Boxes. Each node keeps its containers and Volumes on Btrfs (a subvolume per Volume), and Volumes move between nodes with Btrfs send and receive. End users reach the applications through Traefik over HTTPS; operators and CI use the kt CLI or the GitHub Action against the API.](docs/images/architecture.svg)

- **Control plane.** `kt master serve` runs the API server (HTTPS with mTLS client
  certificates), the scheduler, the controllers (rollouts, CronJobs, repair,
  autoscaling), and the route configuration for Traefik. Its state lives in
  etcd, which listens only on a local Unix socket.
- **Nodes.** On every node an agent (`kt worker run`) receives its assignments
  from the API, runs the instances with runc, and reports their status.
  Node 1, `master-worker-node`, runs on the master host and holds the system
  Boxes: Traefik and the monitoring stack. Node 2 runs your Boxes.
- **Traffic.** End users reach applications through Traefik, the application
  load balancer, on ports 80/443. Traefik reads its routes from the API and
  forwards each request to a ready instance, across nodes when needed.
- **Management.** Operators and CI use the `kt` CLI or the GitHub Action, both
  talking to the API with their own identity.

## Benchmark

Kontiner against Docker Swarm and k3s. The best value in each row is bold.

### One node

10 replicas, 20 December 2026.

| | Kontiner | Docker Swarm | k3s |
|---|---|---|---|
| Deploy 1 replica | **0.51 s** | 1.56 s | 2.23 s |
| Scale 1 to 10 | **1.69 s** | 2.43 s | 2.31 s |
| Rolling update of 10 | **7.17 s** | 18.8 s | 10.2 s |
| Delete 10 | **0.21 s** | 3.26 s | 0.30 s |
| Recover from a crash right after a deploy | **1.10 s** | 2.00 s | 1.46 s |
| Recover from a crash after 2 quiet minutes | **1.12 s** | 1.77 s | 1.66 s |
| HTTP requests/s, new connection each time | **10,730** | 6,313 | 9,067 |
| Orchestrator memory, no containers | **143 MiB** | 162 MiB | 685 MiB |
| Orchestrator CPU, no containers (% of a core) | 2.40% | **0.80%** | 4.90% |

Each ran in its own identical VM (4 vCPU, 3 GiB) with the same nginx image; the
speed tests ran one VM at a time. Values are medians of three runs; crash
recovery is two runs, memory and CPU are one. Kontiner was built from source. It checks a starting container more often
than the once a second set for the others, which explains much of its lead in
rollouts.

Kontiner has the kernel forward web traffic to the containers, as k3s does. Web
traffic is measured with a new connection for every request. These numbers are
for a server without a firewall: with one such as ufw, Kontiner forwards web
traffic [another, slower way](docs/networking.md#nodeport-modes-kernel-and-proxy).

### Two nodes

12 replicas spread over two smaller VMs (2 vCPU each; 1.5 GiB and 1 GiB),
22 December 2026.

| | Kontiner | Docker Swarm | k3s |
|---|---|---|---|
| Deploy 1 replica | **0.49 s** | 1.55 s | 2.56 s |
| Scale 1 to 12 | **1.79 s** | 2.66 s | 2.99 s |
| Rolling update of 12 | **8.93 s** | 23.1 s | 13.0 s |
| Delete 12 | **0.30 s** | 3.30 s | 0.46 s |
| Drain a node | 4.09 s | 6.27 s | **3.31 s** |
| Requests failed during updates and drains | 6 of 4,156 | **1 of 8,039** | 147 of 6,646 |
| Requests stop failing after a node loses power | 31 s | **10 s** | 154 s |
| Replace the replicas of a node that lost power | only after `kt node fence` | **16 s** | 350 s |
| HTTP requests/s, new connection each time | **4,862** | 3,197 | 4,458 |
| Orchestrator memory, 12 containers, both nodes | **159 MiB** | 410 MiB | 1,100 MiB |

**Kontiner does not replace a lost node's replicas by itself.** After 30 seconds
without a report it stops sending traffic to them, and an operator runs
`kt node fence` to replace them, which took 2 and 18 s in two runs.

These are small VMs on one laptop, so they say little about large clusters.
[Method, caveats, and how to run it](scripts/bench/README.md).

## Quick start

Three steps: the master, a worker node, then the CLI on your own machine. Every
command installs the latest [release](https://github.com/savana-id/kontiner/releases)
for Linux amd64/arm64 and verifies its checksum.

### 1. Install the master

Prepare a Linux host with systemd, cgroup v2, `runc`, and networking tools,
then run this on the master host. No options are required:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sudo sh -s -- master
```

The installer sets everything up until the cluster is ready to use:

- The master address defaults to the host's private IPv4 address (the source
  address of the default route, or the first private address outside bridges
  such as docker0/kontiner0). Use `--address 10.0.0.5` to pick another IP, and
  `--advertise kontiner.lab.example` to add DNS names or IPs to the API certificate.
- The system worker's data directory (`/var/lib/kontiner-system-worker`) must be
  on Btrfs. If it is not, the installer creates a sparse 30G Btrfs image at
  `/var/lib/kontiner-system-worker.img`, records it in `/etc/fstab`, and mounts
  it. Change the size with `--btrfs-image 50G` (or
  [resize it later](docs/setup-worker.md#resize-the-btrfs-image)), turn this off with
  `--no-btrfs-image`, or use your own Btrfs mount with `--worker-data-dir DIR`.
  If `btrfs-progs` is missing, the installer installs it with `apt-get` or
  `dnf`.
- When ufw is active, the installer opens what Kontiner needs: the API port,
  DNS and forwarding on `kontiner0`, and IP-in-IP between nodes. Skip this with
  `--no-firewall`. [Host firewall](docs/networking.md#host-firewall)
- The master API runs at `https://ADDRESS:9433` under `kontiner-control-plane.target`,
  together with `master-worker-node` for system Boxes (monitoring, Traefik, the Vault operator).
- An admin user is created, and the user who ran `sudo` gets a `master` context,
  so `kt get nodes` works right away without `sudo`.
- At the end, the installer prints a **ready-to-copy command for installing a
  worker node** (with the token, CA fingerprint, and master version filled in),
  plus the commands for using `kt` from another machine.

You can still set every option yourself, for example:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | \
  sudo sh -s -- master --address 10.0.0.5 --advertise kontiner.lab.example --btrfs-image 50G
```

A Btrfs image is fine for labs and single hosts; in production, use a real
Btrfs disk. Full list of options: [Master guide](docs/setup-master.md#options)

### 2. Install a worker node

On the worker host, run the command the master printed in step 1. It looks like this:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/install.sh | sudo env KONTINER_JOIN_TOKEN=TOKEN sh -s -- worker --server https://10.0.0.5:9433 --ca-sha256 sha256:CA_FINGERPRINT --version vX.Y.Z
```

- A token can be used once and is valid for 1 hour. For the next worker, create
  a new token on the master:
  `sudo -u kontiner-master kt node token create --ttl 1h --data-dir /var/lib/kontiner-master`.
- The node name defaults to the worker's hostname; change it with `--name worker-a`.
- The installer and worker version are pinned to the master's version, because
  a worker must never be newer than the master.
- Worker data lives in `/var/lib/kontiner`. As on the master, if it is not on
  Btrfs the installer creates a 30G Btrfs image automatically; `--btrfs-image SIZE`,
  `--no-btrfs-image`, and `--worker-data-dir DIR` work here too. Add
  `--open-nodeports` to also open NodePorts 30000–32767 in ufw. Rerunning the
  installer reuses the worker identity it already stored. [Worker guide](docs/setup-worker.md#install-a-worker-node)

- Replicas are spread over the regular workers. The master host runs system Boxes
  only, so with one worker every replica runs there: add a second one to survive
  the loss of a node.

From the master host, check that the node is `Ready`:

```sh
kt get nodes
```

### 3. Install the CLI

On the master host, `kt` is already installed and ready to use. For other
machines (a laptop, CI), create credentials on the master, copy the directory to
that machine, then install the CLI together with its context (without `sudo`):

```sh
# on the master
sudo kt master user create alice --role operator --data-dir /var/lib/kontiner-master --out ./alice && sudo chown -R "$USER" ./alice
# on the other machine, after copying ./alice
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sh -s -- --server https://10.0.0.5:9433 --credentials ./alice
kt get nodes
```

Without `--server`/`--credentials`, the installer only installs the `kt` binary
into `/usr/local/bin`, with `sudo` if needed. More details: [Install only the CLI binary](#install-only-the-cli-binary).

### Manage the services

```sh
sudo systemctl restart kontiner-control-plane.target  # master and system worker
sudo systemctl restart kontiner-worker.service        # on a worker node host
sudo journalctl -u kontiner-master -u kontiner-master-worker -n 50 --no-pager
```

### Upgrade

Upgrade the master first, then the workers one at a time:

```sh
sudo kt upgrade
```

The master gets the latest release, after a backup of its state. A worker gets
the master's version. The command asks before it changes anything, and waits until
the node reports the new version. Every container on the host restarts, so
[drain a worker](docs/upgrade.md#upgrading-one-worker) first if others can take
over its instances.

Hosts older than v0.1.38 do not have the command yet. Upgrade them once with the
installer, using `master` or `worker` and the same version on every host:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/install.sh | sudo sh -s -- worker --version vX.Y.Z
```

### Back up

Volumes live on one node's disk, so keep copies elsewhere. From v0.1.39, each host
can back itself up to an S3-compatible bucket every day:

```sh
kt backup keygen --out kontiner-backup.key   # once, on your own computer
sudo kt backup enable                        # on every host, after writing /etc/kontiner/backup.env
sudo kt backup run                           # make the first backup now
sudo kt backup list                          # the newest copy of everything, on all nodes
```

Keep the private key away from the cluster, in two places: without it no backup
can be restored. A restore always makes a new volume. Settings, restoring, and
rebuilding a lost master: [Backups](docs/backup.md).

To remove Kontiner, see [Uninstall](#uninstall). To install step by step from
a repository checkout (building `kt`, Btrfs, systemd units, joining, and
contexts), see [Install from source](docs/install-from-source.md).

### Single-host demo from source

The demo builds `kt` with Go 1.26+ and GNU Make and runs the master on port
9443. Run it from a repository checkout:

```sh
git clone https://github.com/savana-id/kontiner.git && cd kontiner
scripts/setup-demo.sh up            # also: status, down, purge
REDIS=1 scripts/setup-demo.sh up    # optional: deploy Redis and a CLI tour
POSTGRES=1 scripts/setup-demo.sh     # optional: deploy and test PostgreSQL
export KONTINER_CONFIG=~/kontiner-demo/config.json
bin/kt get nodes
```

A new demo that only enables monitoring or Vault uses `master-worker-node`.
Use `SYSTEM_WORKER=1` to choose that mode explicitly. The single-host
Redis/PostgreSQL demos use a regular worker. [Demo options](docs/setup-master.md#single-host-demo)

### Deploy

Workers must be able to pull the image from an HTTPS registry (see `kt registry init` in [worker setup](docs/setup-worker.md)).

```yaml
# hello.yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: { name: hello }
spec:
  members: [{ kind: Workload, name: hello }]
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: { name: hello }
spec:
  image: registry.lab.example/hello:1.0
  replicas: 1
  resources:
    requests: { cpu: 100m, memory: 64Mi }
    limits: { cpu: 250m, memory: 128Mi, pids: 64 }
  readiness: { path: /ready, port: 8080 }
```

Use the demo context or an operator context to run the commands below. The
installer already added a `master` context for the user who ran `sudo`. As
root, prefix `kt` commands with
`sudo env KONTINER_CONFIG=/etc/kontiner/admin-context.json`.

```sh
kt apply -f hello.yaml --dry-run     # validate only
kt apply -f hello.yaml --wait
kt describe box hello
```

Want a complete example application? `kt box init` writes a `box.yaml` with
Gitea (self-hosted Git with a web UI) and its PostgreSQL database, both from Docker Hub:

```sh
kt box init                          # or: kt box init NAME [-f FILE] [--host git.example.com]
kt secret set gitea credentials \
  --from-literal db_password=$(openssl rand -hex 24) \
  --from-literal secret_key=$(openssl rand -hex 32)
kt apply -f box.yaml --wait          # then open http://WORKER_IP:30300/
```

To see logs and metrics in Grafana, install the monitoring Box. Prometheus can
also scrape your own metrics endpoints, such as a shared OpenTelemetry Collector
([application metrics](docs/observability.md#application-metrics-with-opentelemetry)):

```sh
kt setup monitoring
kt setup monitoring --scrape otel=metrics.otel:8889   # NAME=HOST:PORT[/PATH]; repeatable
```

To serve an application by hostname over HTTPS, install Traefik once, then add
an Ingress to the Box. A single Traefik on `master-worker-node` serves every
Ingress on ports 80/443 ([Ingress and TLS](docs/networking.md#ingress-public-and-tls)):

```sh
kt setup traefik                                  # ports 80 and 443
kt setup traefik --http-port 8080 --https-port 8443   # other ports; rerun to change them
```

See [Choosing or changing the Traefik ports](docs/networking.md#choosing-or-changing-the-traefik-ports) for the firewall and router side.

A worker can also run a Box from a local file without a master: copy `hello.yaml` to `/var/lib/kontiner/boxes/` and run `sudo kt worker run` ([standalone mode](docs/setup-worker.md#standalone-mode-without-a-master)).

Next: [master setup](docs/setup-master.md), [worker setup](docs/setup-worker.md), [deploying a Box](docs/deploy-box.md), [monitoring](docs/observability.md), and the [implementation status](tasks.md). The master uses embedded etcd by default.

Ready-made example manifests are in [`scripts/samples/`](scripts/samples), including `web.yaml` (stateless), `redis.yaml` (stateful), and [PostgreSQL active/passive](scripts/samples/postgres-active-passive.md) with streaming replication and manual failover.

### Viewing resources

`kt get KIND` accepts plural names, singular names, or short names:

| Kind | Also accepted |
|---|---|
| `nodes` | `node`, `no` |
| `boxes` | `box`, `bx` |
| `workloads` | `workload`, `wl` |
| `services` | `service`, `svc` |
| `ingresses` | `ingress`, `ing` |
| `volumes` | `volume`, `vol` |
| `cronjobs` | `cronjob`, `cj`, `cron` |
| `instances` | `instance`, `inst`, `ins` |
| `operations` | `operation`, `op`, `ops` |
| `configs` | `config`, `cfg` |
| `secrets` | `secret` |
| `external-secrets` | `external-secret`, `externalsecret`, `externalsecrets`, `es` |
| `plugins` | `plugin` |
| `kinds` | `kind`, `crd`, `crds` |
| `objects` | `object`, `obj` |

Examples: `kt get box`, `kt get svc --output json`, `kt describe bx shop`, `kt delete bx shop`. A kind added by a plugin works too: `kt get kinds` lists them. A deployer (CI) identity only sees resources of the Boxes it is allowed to use.

Give a NAME to see one object (an ID for instances and operations), and
`-o`/`--output` to choose `text`, `json`, or `yaml`. `kt describe KIND NAME`
works for every kind: it shows the object's spec from the Box's desired
revision, its live status, and, for workloads and nodes, their instances.
When two Boxes use the same name, pick one with `--box`.

```sh
kt get svc web -o yaml           # one Service
kt describe wl web               # spec, status, and instances of a Workload
kt describe svc web --box shop -o json
kt describe node worker-a        # node status and the instances on it
kt describe inst shop-web-1a2b3c4d
```

## Uninstall

On the master or worker host, run `uninstall.sh`. For a worker that has joined
a cluster, run `kt node drain NODE` from the master first.

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/uninstall.sh | sudo sh -s --
```

By default, the script stops and disables the services and removes leftover
containers, the `kontiner0` bridge and the `kontiner` nft tables, the systemd
units, and `/usr/local/bin/kt`. Data and `/etc/kontiner` are kept, so the
installer can reinstall with the same CA, etcd data, worker identity, and
volumes. Add `--purge` to also remove the data directories (including every
volume), the installer-created Btrfs image and its fstab entry,
`/etc/kontiner`, the `kontiner-master` user, and the `master` context and
credentials of the user who ran `sudo`. The script asks for confirmation;
without a terminal, use `--purge --yes`. This removal cannot be undone.

## Install only the CLI binary

For Linux amd64 and arm64, with no Go and no GitHub login. Installs the latest release:

```sh
curl -fsSL https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sh
kt version
```

A specific version (for scripts and CI), with the installer from the same release:

```sh
curl -fsSL https://github.com/savana-id/kontiner/releases/download/v0.1.40/install.sh | sh -s -- --version v0.1.40
```

- The binary goes into `/usr/local/bin`. Without root, only that last step uses `sudo`, which may ask for your password. To install without root, choose a directory: `--bin-dir ~/.local/bin`.
- Without `--version`, the latest release is installed.
- Run the same command with a newer version to upgrade. A master or worker host
  is upgraded with `sudo kt upgrade`, the master first ([rolling upgrades](docs/upgrade.md)).
- The installer picks the binary for your architecture, then verifies its SHA-256 against the release's `SHA256SUMS`.
- `latest` is resolved once to a single tag. The binary and `SHA256SUMS` are always fetched from that tag.
- Downloads use HTTPS only (TLS 1.2+, no redirects to HTTP), with either curl or wget.
- In CI, pin the same tag for `install.sh` and `--version`. Releases before `v0.1.1` do not ship `install.sh` as an asset; for those, fetch the installer from `https://raw.githubusercontent.com/savana-id/kontiner/TAG/install.sh`.
- The installer also checks that the binary runs and reports the expected version before it atomically replaces the old binary. If anything fails, the old binary stays intact.

Manual verification without the installer:

```sh
curl -fsSLO https://github.com/savana-id/kontiner/releases/latest/download/kt-linux-amd64
curl -fsSLO https://github.com/savana-id/kontiner/releases/latest/download/SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing
gh attestation verify kt-linux-amd64 --repo savana-id/kontiner   # build provenance
```

A checksum only proves the download is intact. The artifact's origin is proven by GitHub's build provenance attestation, which you can verify with `gh attestation verify`.

Every merge to `main` that changes code becomes a release once CI passes (`.github/workflows/auto-release.yml`): the patch version goes up (`v0.1.0` → `v0.1.1`). The pull request label `release:minor` bumps the minor version, `release:skip` creates no release, and merges that only change documentation (`docs/`, `*.md`) are not released. A `vX.Y.Z` tag pushed by hand is released too (`.github/workflows/release.yml`). The action's `v1` tag is only moved deliberately (`promote-action.yml`). Artifacts are built with `scripts/dist.sh`, and `scripts/test-install.sh` tests the installer offline.

## Deploy from GitHub Actions

The **Kontiner Deploy** action runs `kt apply -f <manifest> --wait` from a
GitHub workflow: it downloads `kt` from the chosen release, verifies it against
`SHA256SUMS`, applies the Box manifest, waits for the rollout, then fills in the
outputs and the job summary.

### 1. What you need

| Requirement | Where it comes from |
| --- | --- |
| A Kontiner API the runner can reach over HTTPS | GitHub runners (`ubuntu-latest`) need a public address. For a private API, use a self-hosted runner on the cluster network. |
| A Box manifest in the application repo, for example `deploy/box.yaml` | [docs/deploy-box.md](docs/deploy-box.md) |
| An image already pushed to a registry the workers can reach | Build and push it in an earlier job |
| A deployer identity (client certificate) | Issued on the master host, see step 2 |

### 2. Issue a deployer identity

Run this on the master host. Replace `hello` with the Box name.

```sh
sudo /usr/local/bin/kt master user create github-ci-hello \
  --role deployer --box hello --valid-for 720h \
  --data-dir /var/lib/kontiner-master --out ci/
```

This writes `ci/ca.crt`, `ci/client.crt`, and `ci/client.key`. `--box` limits
the identity to that Box. The deployer role can apply, roll back, change
workloads (scale/env), view the Box, and view and cancel its own operations; it
cannot manage nodes, secrets, or identities.

### 3. Store them as GitHub secrets

In the application repo: **Settings → Environments → New environment** (for
example `production`), then add these four secrets:

| Secret | Contents |
| --- | --- |
| `KONTINER_SERVER` | The API URL, for example `https://kontiner.example.com:9433` or `https://203.0.113.10:9443` |
| `KONTINER_CA_CERT` | contents of `ci/ca.crt` |
| `KONTINER_CLIENT_CERT` | contents of `ci/client.crt` |
| `KONTINER_CLIENT_KEY` | contents of `ci/client.key` |

Or with the `gh` CLI:

```sh
gh secret set KONTINER_SERVER --env production --body https://kontiner.example.com:9433
gh secret set KONTINER_CA_CERT --env production < ci/ca.crt
gh secret set KONTINER_CLIENT_CERT --env production < ci/client.crt
gh secret set KONTINER_CLIENT_KEY --env production < ci/client.key
rm -rf ci/   # don't keep the key on disk longer than needed
```

The host in `KONTINER_SERVER` must be listed in the API server certificate: a
name or IP from the master's `--advertise`. The deployer certificate expires
according to `--valid-for`. Reissue it and update `KONTINER_CLIENT_CERT` and
`KONTINER_CLIENT_KEY` before that date.

### 4. Workflow

Save this as `.github/workflows/deploy.yml` in the application repo
(also available at [examples/github-actions/deploy.yml](examples/github-actions/deploy.yml)):

```yaml
name: Deploy
on:
  push:
    branches: [main]
permissions:
  contents: read
concurrency:            # one deploy per Box; the next push waits
  group: deploy-hello
  cancel-in-progress: false
jobs:
  deploy:
    runs-on: ubuntu-latest
    environment: production
    steps:
      - uses: actions/checkout@v5
      - id: deploy
        uses: savana-id/kontiner@v0.1.40
        with:
          kontiner-version: v0.1.40
          manifest: deploy/box.yaml
          server: ${{ secrets.KONTINER_SERVER }}
          ca-cert: ${{ secrets.KONTINER_CA_CERT }}
          client-cert: ${{ secrets.KONTINER_CLIENT_CERT }}
          client-key: ${{ secrets.KONTINER_CLIENT_KEY }}
          timeout: 10m
      - if: always()
        run: echo "Box ${{ steps.deploy.outputs.box }}: ${{ steps.deploy.outputs.status }} (${{ steps.deploy.outputs.operation-id }})"
```

`savana-id/kontiner@v0.1.40` is the action at the repo root, the same one as on
the Marketplace; releases before `v0.1.2` only have the path
`savana-id/kontiner/actions/kontiner-deploy@<tag>`. The `@v1` tag works only
after it has been promoted (`promote-action.yml`). For an action version that
never changes, pin a commit SHA: `savana-id/kontiner@<sha40> # v0.1.40`.

### Inputs

| Input | Required | Default | Description |
| --- | --- | --- | --- |
| `manifest` | yes | | Path to the Box manifest, relative to the workspace |
| `kontiner-version` | yes | | The `kt` release to run, for example `v0.1.40`. `latest` is rejected so deploys are reproducible. Must be compatible with the master's version. |
| `server` | yes, unless `context` is used | | `https://` URL of the Kontiner API |
| `ca-cert` | with `server` | | PEM of the cluster CA |
| `client-cert` | with `server` | | PEM of the deployer certificate |
| `client-key` | with `server` | | PEM of the deployer key |
| `context` | no | | Name of a `kt` context already configured on a self-hosted runner, instead of the four connection inputs |
| `timeout` | no | `15m` | How long to wait for the rollout. A timeout does not cancel the operation. |
| `download-url` | no | GitHub release | An `https://` mirror of the release assets; still verified against `SHA256SUMS` |

### Outputs

| Output | Contents |
| --- | --- |
| `operation-id` | ID of the apply operation (also set on timeout) |
| `box` | Box name |
| `status` | `Succeeded`, `Failed`, `Aborted`, `Running` (timeout), or `Error` |
| `timed-out` | `"true"` when the wait ran out and the operation is still running |

The step fails when the status is not `Succeeded`. After a timeout, continue
with `kt operation wait <operation-id>`. An "another operation is running"
error means another deploy for the same Box has not finished; the
`concurrency` block above prevents it. The full guide, the exit code contract,
and how the action works are in [docs/deploy-box.md](docs/deploy-box.md#deploying-from-ci).

## Getting started with development

Use Go 1.26 or a compatible newer version, and GNU Make.

```sh
make help
make check
./bin/kt --help
```

Run `make test` for the Go tests, `make test-race` for the race detector, and
`make fmt` to format Go code. Use `make test PKG=./internal/image
TEST_FLAGS=-v` to test a single package.

`make test-install` and `make test-action` run local integration tests.
`make dist TAG=v0.1.40` builds Linux amd64/arm64 binaries and `SHA256SUMS` in
`dist/v0.1.40/`. `make clean` removes local binaries from `bin/`.
