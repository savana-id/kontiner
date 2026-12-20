# Benchmark: Kontiner vs Docker Swarm vs k3s

Speed on one node. Every orchestrator runs in its own identical VM and is timed
by the same code (`bench.py`).

## Results (2026-12-20)

Kontiner built from this branch, Docker 29.10.2, k3s v1.37.4+k3s1. VM: 4 vCPU,
3 GiB, Ubuntu 24.04, on a Ryzen 5 PRO 5650U laptop. Medians of 3 runs; crash
recovery is 2 runs, footprint is 1.

| | Kontiner | Docker Swarm | k3s |
|---|---|---|---|
| Deploy 1 replica | **0.49 s** | 1.57 s | 2.26 s |
| Scale 1 to 10 | **2.09 s** | 2.67 s | 2.33 s |
| Rolling update of 10 | **7.18 s** | 19.2 s | 10.2 s |
| Delete 10 | **0.21 s** | 3.32 s | 0.30 s |
| Recover from a crash right after a deploy | **1.14 s** | 2.00 s | 1.46 s |
| Recover from a crash after 2 quiet minutes | **1.09 s** | 1.77 s | 1.66 s |
| HTTP requests/s, kept-open connections | 18,885 | 12,718 | **29,062** |
| HTTP requests/s, new connection each time | 5,505 | 4,072 | **9,226** |
| Orchestrator memory, no containers | **101 MiB** | 160 MiB | 677 MiB |
| Orchestrator CPU, no containers (% of a core) | 2.30% | **0.70%** | 5.00% |
| HTTP 99th percentile latency, kept-open | 12.3 ms | 20.4 ms | **6.09 ms** |
| Orchestrator memory, 10 containers | **144 MiB** | 243 MiB | 755 MiB |
| Orchestrator CPU, 10 containers (% of a core) | **2.50%** | 14.7% | 7.80% |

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
- **Scaling is close.** One of three k3s runs (1.91 s) beat all of Kontiner's
  (2.03 to 2.10 s). In a newer VM Kontiner took 1.65 s; why it varies is not known.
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
