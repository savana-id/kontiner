# Benchmark: Kontiner vs Docker Swarm vs k3s

Every orchestrator runs in identical VMs and is timed by the same code: `bench.py`
on one node, `multi.py` on two.

## One node (2026-12-20)

Kontiner built from this branch, Docker 29.10.2, k3s v1.37.4+k3s1. VM: 4 vCPU,
3 GiB, Ubuntu 24.04, on a Ryzen 5 PRO 5650U laptop. Medians of 3 runs; crash
recovery is 2 runs, footprint is 1.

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
| Orchestrator memory, 10 containers | **188 MiB** | 235 MiB | 752 MiB |
| Orchestrator CPU, 10 containers (% of a core) | **2.80%** | 13.7% | 7.70% |

Read these with care:

- **One laptop, few runs.** Small gaps may be noise.
- **Readiness checks differ.** Kontiner retries a starting container after 50 ms
  and slows to once a second; Swarm and k3s check every second as configured.
  That explains much of Kontiner's lead in rollouts.
- **Only a first crash is measured.** Kontiner waits 10 s before the second
  repair in a row, then doubles the wait up to 2 minutes.
- **HTTP runs share the VM's 4 CPUs** with `wrk` and nginx: compare the columns,
  not the absolute numbers.
- **Kontiner** forwards NodePorts in the kernel here, its default on a host
  without a firewall. With one it uses a slower proxy, not shown here
  (`KT_NODEPORTS=proxy` for `run.sh` measures it).
- **Web traffic is measured with a new connection for every request.** It says
  nothing about clients that keep connections open. k3s's third run fell to 4,316
  requests/s, the first two were 9,067 and 9,272, and `wrk` logged some write
  errors on it.
- **Scaling varies** between sessions for Kontiner, from 1.4 to 2.1 s. One kernel
  mode rolling update in an earlier session took 12.6 s; the cause is not known.
- **Kontiner's memory includes its mapped etcd file** (84 MB when last checked,
  after a day of test runs; the processes' own memory was about 36 MiB). A new VM
  showed 74 MiB.
- The columns were measured in separate sessions on the same day. The crash tests
  of Swarm and k3s are from before they were reached over the node's address.
- k3s runs without Traefik, metrics-server, servicelb, and local-storage. Swarm
  uses `--update-monitor 1s` (default 5s), which adds at least 1 s per replica.
- Kontiner has `scaling.mode: manual`; its default autoscaler changes the count.

## Two nodes (2026-12-22)

Kontiner built from `084d7fb` plus the connection tracking fix described below; Docker and k3s as above. VMs: 2 vCPU
each, 1.5 GiB (control plane, also runs containers) and 1 GiB. 12 replicas, 6 per
node. Medians of 3 runs; node loss is 2 runs, footprint is 1.

| | Kontiner | Docker Swarm | k3s |
|---|---|---|---|
| Deploy 1 replica | **0.49 s** | 1.55 s | 2.56 s |
| Scale 1 to 12 | **1.79 s** | 2.66 s | 2.99 s |
| Rolling update of 12 | **8.93 s** | 23.1 s | 13.0 s |
| Failed requests, 3 updates | 2 of 2,125 | **0 of 5,592** | 74 of 2,665 |
| Delete 12 | **0.30 s** | 3.30 s | 0.46 s |
| Drain a node | 4.09 s | 6.27 s | **3.31 s** |
| Failed requests, 3 drains | 4 of 2,031 | **1 of 2,447** | 73 of 3,981 |
| Power loss: replicas replaced after | never; 18.0 and 1.7 s after `kt node fence` | **16.4 and 15.0 s** | 350 and 350 s |
| Power loss: last failed request after | 31.2 and 29.8 s | **5.4 and 10.2 s** | 154 and 145 s |
| Power loss: failed requests | 230 of 17,326 | 57 of 1,904 | 536 of 46,160 |
| HTTP requests/s, new connection each time | **4,862** | 3,197 | 4,458 |
| Memory, no containers (control plane + other node) | **71 + 35 MiB** | 172 + 162 MiB | 759 + 258 MiB |
| Memory, 12 containers | **98 + 62 MiB** | 210 + 200 MiB | 807 + 293 MiB |
| CPU, 12 containers (% of a core) | **2.6 + 0.2** | 8.1 + 8.8 | 6.5 + 3.3 |

Read these with care:

- **Kontiner does not replace a lost node's instances by itself**, by design: an
  operator runs `kt node fence`. The benchmark waits two minutes, then does. It
  is not known why one of the two replacements took 18 s; the power-off of that run
  was slow too (5.7 s instead of 0.4 s), so the laptop may have been busy.
- **Lost nodes got a fix after a first run.** The master now stops sending traffic
  to a node 30 s after its last report, and the kernel forgets unanswered
  connections after 3 s, so that a reused client port is not sent to the dead node
  again. Before, requests failed until the fence (970 of 2,533).
- **This benchmark found a bug, fixed before these results.** The node running an
  instance remembered finished NodePort connections from other nodes for two
  minutes, so its connection tracking table (6,656 entries on the 1 GiB VM) filled
  and the kernel dropped new connections: three runs gave 39, 51, and 1,636
  requests/s. Kontiner without the fix still does this.
- **Sessions differ.** Kontiner's deploys and updates were 20 to 35% slower in an
  earlier session the same day. All columns are from one session, except the power
  loss rows: Swarm's and k3s's are from the earlier session, Kontiner's from a
  later one with the lost node fix, whose other results were within about 20% of
  these.
- **Failed requests during a power loss are not comparable as a share**: the
  tests ran for different times, and a client waiting on a dead node sends fewer.
- **k3s runs with defaults**: it waits 5 minutes before replacing the pods of an
  unreachable node, and has no `preStop` delay or PodDisruptionBudget, which would
  reduce the failed requests and slow its drain.
- **The two-node VMs are smaller**, so do not compare these with the one-node
  results. "Nodes" share one laptop: the network between them is unrealistically
  fast.

## Method

Same nginx image, pinned by digest and already cached; 1 s health check; surge
1, unavailable 0; the same CPU and memory limits. Processes are counted in
`/proc`, serving is an HTTP 200 on the NodePort, and readiness is each
orchestrator's own API. The one-node speed tests run with only one VM up.

With two nodes, the driver runs on the host. During updates, drains, and power
loss, four clients each open a new connection every 50 ms and give up after 1 s,
always to the control plane node's address. `wrk` runs on that node too. Power
loss is `incus stop --force` on the other node.

## Run it

Needs Incus with VM support and about 6 GB of free RAM.

```sh
scripts/bench/run.sh OUTDIR                 # everything, about 35 minutes
scripts/bench/run.sh OUTDIR swarm           # one orchestrator
SPEED_ONLY=1 scripts/bench/run.sh OUTDIR kt  # without the crash tests
```

`run.sh` expects the VMs `ktbench-kt`, `ktbench-swarm`, and `ktbench-k3s`, stopped.
Make one and copy it:

1. `incus launch images:ubuntu/24.04/cloud ktbench-base --vm -c limits.cpu=4 -c limits.memory=3GiB -d root,size=16GiB`
2. Inside it, install `btrfs-progs runc nftables iptables jq wrk python3 curl`,
   Docker (get.docker.com), and k3s (get.k3s.io), then disable the `docker`,
   `docker.socket`, `containerd`, and `k3s` units.
3. Push a static `kt` (`CGO_ENABLED=0 go build ./cmd/kt`) to `/usr/local/bin/kt`.
4. Stop it and `incus copy` it to the three names. Copies share a machine-id, so
   give each its own address:
   `incus config device override ktbench-kt eth0 ipv4.address=...`

### Two nodes

```sh
CGO_ENABLED=0 go build -o /tmp/kt ./cmd/kt
KT=/tmp/kt scripts/bench/multi.sh OUTDIR       # everything, about 40 minutes
KT=/tmp/kt scripts/bench/multi.sh OUTDIR kt    # one orchestrator
```

It needs only `ktbench-base` and about 3.5 GB of free RAM. It **deletes and
recreates** the VMs `ktbench-m1` and `ktbench-m2`, and stops them if the host has
less than 600 MiB left (`MIN_FREE_MIB`). `SUBNET` and `NET` name the Incus bridge.
