# Benchmark: Kontiner vs Docker Swarm vs k3s

Speed on one node. Every orchestrator runs in its own identical VM and is timed
by the same code (`bench.py`).

## Results (2026-12-20)

Kontiner built from this branch, Docker 29.10.2, k3s v1.37.4+k3s1. VM: 4 vCPU,
3 GiB, Ubuntu 24.04, on a Ryzen 5 PRO 5650U laptop. Medians of 3 runs; crash
recovery is 2 runs, footprint is 1.

| | Kontiner | Kontiner, proxy mode | Docker Swarm | k3s |
|---|---|---|---|---|
| Deploy 1 replica | 0.51 s | **0.48 s** | 1.56 s | 2.23 s |
| Scale 1 to 10 | 1.69 s | **1.55 s** | 2.43 s | 2.31 s |
| Rolling update of 10 | **7.17 s** | 7.19 s | 18.8 s | 10.2 s |
| Delete 10 | 0.21 s | **0.20 s** | 3.26 s | 0.30 s |
| Recover from a crash right after a deploy | **1.10 s** | not run | 2.00 s | 1.46 s |
| Recover from a crash after 2 quiet minutes | **1.12 s** | not run | 1.77 s | 1.66 s |
| HTTP requests/s, kept-open connections | 27,308 | 20,223 | 19,308 | **28,616** |
| HTTP requests/s, new connection each time | **10,730** | 6,440 | 6,313 | 9,067 |
| Orchestrator memory, no containers | 143 MiB | **136 MiB** | 162 MiB | 685 MiB |
| Orchestrator CPU, no containers (% of a core) | 2.40% | 2.10% | **0.80%** | 4.90% |
| HTTP 99th percentile latency, kept-open | 12.6 ms | 10.5 ms | 7.42 ms | **4.72 ms** |
| Orchestrator memory, 10 containers | 188 MiB | **178 MiB** | 235 MiB | 752 MiB |
| Orchestrator CPU, 10 containers (% of a core) | 2.80% | **2.60%** | 13.7% | 7.70% |

Read these with care:

- **One node, one laptop, few runs.** Nothing here covers scheduling across
  nodes, overlay networking, or large clusters, and small gaps may be noise.
- **Readiness checks differ.** Kontiner retries a starting container after 50 ms
  and slows to once a second; Swarm and k3s check every second as configured.
  That explains much of Kontiner's lead in rollouts.
- **Only a first crash is measured.** Kontiner waits 10 s before the second
  repair in a row, then doubles the wait up to 2 minutes.
- **HTTP runs share the VM's 4 CPUs** with `wrk` and nginx: compare the columns,
  not the absolute numbers.
- **Kontiner** forwards NodePorts in the kernel here, its default on a host
  without a firewall. **Proxy mode** is `KT_NODEPORTS=proxy` for `run.sh`.
- **Web traffic is close to k3s.** Kept-open runs were 26,268 to 27,866 requests/s
  against 28,294 to 30,376; in an earlier session Kontiner's were 24,795 to 31,818.
  With new connections k3s's third run fell to 4,316, the first two were 9,067 and
  9,272. `wrk` logged some write errors on k3s. Its tail latency is lower.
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

## Method

Same nginx image, pinned by digest and already cached; 1 s health check; surge
1, unavailable 0; the same CPU and memory limits. Processes are counted in
`/proc`, serving is an HTTP 200 on the NodePort, and readiness is each
orchestrator's own API. The speed tests run with only one VM up.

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
