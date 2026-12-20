# Benchmark: Kontiner vs Docker Swarm vs k3s

Speed on one node. Every orchestrator runs in its own identical VM and is timed
by the same code (`bench.py`).

## Results (2026-12-19)

Kontiner `93cb962`, Docker 29.10.2, k3s v1.37.4+k3s1. VM: 4 vCPU, 3 GiB, Ubuntu
24.04, on a Ryzen 5 PRO 5650U laptop. Median of 3 cycles unless noted.

| | Kontiner | Kontiner, 200 ms intervals | Swarm | k3s |
|---|---|---|---|---|
| Deploy 1 replica (first HTTP 200) | 5.95 s | 0.74 s | 1.67 s | 2.24 s |
| Scale 1 to 10 (all ready) | 5.98 s | 2.80 s | 3.36 s | 1.80 s |
| Rolling update of 10, one at a time | 98.0 s | 18.2 s | 20.7 s | 10.9 s |
| Delete 10 (all processes gone) | 2.01 s | 0.16 s | 3.26 s | 0.29 s |
| HTTP keep-alive, requests/s | 21,807 | 21,090 | 15,210 | 29,481 |
| HTTP new connections, requests/s (first run) | 6,874 | 6,720 | 4,780 | 10,205 |
| Control plane memory, no workload (PSS) | 83 MiB | 103 MiB | 153 MiB | 678 MiB |
| Control plane memory, 10 replicas (PSS) | 125 MiB | 146 MiB | 229 MiB | 748 MiB |
| Recovery, crash right after a deploy (2 runs) | 122 s | not measured | 1.7-2.2 s | 1.4-1.8 s |
| Recovery, crash after 125 s of quiet (2 runs) | 7.0 s | not measured | 1.7-1.8 s | 1.6 s |

Swarm is the median of 6 cycles from two runs.

Read these with care:

- **One node, one laptop.** Nothing here covers scheduling across nodes, overlay
  networking, or large clusters.
- **HTTP runs share the VM's 4 CPUs** with `wrk` and nginx: compare the columns,
  not the absolute numbers.
- **New connections:** only the first run counts. Through Kontiner's NodePort
  proxy the VM's `nf_conntrack` table (65,536) filled up and later runs fell to
  14 requests/s. Swarm and k3s did not collapse.
- **Rolling update outliers:** in both Kontiner columns the first cycle, which
  follows the HTTP test, was slower (112 s and 87 s): the full conntrack table
  stalled `kt apply`. `bench.py` has since moved the HTTP test to the end.
- **Swarm outliers:** one cycle in the first run was 4 to 9 times slower. It did
  not recur in the second run; the cause is unknown.
- **Recovery right after a deploy:** `93cb962` waited 2 minutes after a Box's
  latest operation before repairing it. With the first repair made immediate,
  one run took 8.4 s; crashes in a row then took 11, 21, and 41 s.
- k3s runs without Traefik, metrics-server, servicelb, and local-storage. Swarm
  uses `--update-monitor 1s` (default 5s), which adds at least 1 s per replica.
- Kontiner has `scaling.mode: manual`; its default autoscaler changes the count.

## After the fixes

The same VM and default settings, with the first repair made immediate and
workers and controller acting on changes instead of their 2 s loops:

| | `93cb962` | Now | Swarm | k3s |
|---|---|---|---|---|
| Deploy 1 replica | 5.95 s | 1.61 s | 1.67 s | 2.24 s |
| Scale 1 to 10 | 5.98 s | 3.05 s | 3.36 s | 1.80 s |
| Rolling update of 10 | 98.0 s | 18.5 s (median of 9) | 20.7 s | 10.9 s |
| Delete 10 | 2.01 s | 0.21 s | 3.26 s | 0.29 s |
| Recovery, crash right after a deploy | 122 s | 1.8 s (1 run) | 1.7-2.2 s | 1.4-1.8 s |
| Idle CPU, % of one core | 2.3 | 2.2 | 0.7 | 4.9 |

- The 9 rolling updates ran back to back (14.6 to 24.4 s). In the 3-cycle run
  before them one took 84 s. It did not recur; the cause is unknown.
- Crashes in a row still back off: 9, 18, and 40 s after the first.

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
KT_SYNC=200ms KT_RECONCILE=200ms SPEED_ONLY=1 scripts/bench/run.sh OUTDIR kt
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
