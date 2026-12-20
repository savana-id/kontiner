# Benchmark: Kontiner vs Docker Swarm vs k3s

Speed on one node. Every orchestrator runs in its own identical VM and is timed
by the same code (`bench.py`).

## Results (2026-12-20)

Kontiner built from this branch, Docker 29.10.2, k3s v1.37.4+k3s1. VM: 4 vCPU,
3 GiB, Ubuntu 24.04, on a Ryzen 5 PRO 5650U laptop. Medians of 3 runs; crash
recovery is 2 runs, new connections and footprint are 1.

| | Kontiner | Docker Swarm | k3s |
|---|---|---|---|
| Deploy 1 replica | **0.48 s** | 1.56 s | 2.23 s |
| Scale 1 to 10 | **1.65 s** | 2.47 s | 2.38 s |
| Rolling update of 10 | **7.11 s** | 18.8 s | 10.2 s |
| Delete 10 | **0.20 s** | 3.24 s | 0.23 s |
| Recover from a crash right after a deploy | **1.09 s** | 1.99 s | 1.61 s |
| Recover from a crash after 2 quiet minutes | **1.13 s** | 1.76 s | 1.65 s |
| HTTP requests/s, kept-open connections | 20,937 | 14,676 | **27,579** |
| HTTP requests/s, new connection each time | 6,136 | 4,664 | **9,170** |
| Orchestrator memory, no containers | **74.4 MiB** | 154 MiB | 666 MiB |
| Orchestrator CPU, no containers (% of a core) | 2.00% | **0.50%** | 4.70% |
| HTTP 99th percentile latency, kept-open | 10.6 ms | 14.6 ms | **9.57 ms** |
| Orchestrator memory, 10 containers | **118 MiB** | 231 MiB | 733 MiB |
| Orchestrator CPU, 10 containers (% of a core) | **2.60%** | 12.4% | 8.20% |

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
- **New connections:** the first run counts. Kontiner's row was measured again
  after the worker began to shorten connection tracking of finished NodePort
  connections; four 5 s runs in a row gave 6,136, 6,131, 4,988, and 6,200
  requests/s. Before that, the VM's `nf_conntrack` table (65,536) filled up and
  the third run fell to 10. The other rows are from the build before this change.
- k3s runs without Traefik, metrics-server, servicelb, and local-storage. Swarm
  uses `--update-monitor 1s` (default 5s), which adds at least 1 s per replica.
- Kontiner has `scaling.mode: manual`; its default autoscaler changes the count.
- The Swarm and k3s crash tests are from 2026-12-19, the rest from 2026-12-20.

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
