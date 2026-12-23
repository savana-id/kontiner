# Kontiner Operator Guide

This guide explains how to set up and operate a small Kontiner cluster. For the full architectural background, read [DESIGN.md](../DESIGN.md).

Start with the [Quick start](../README.md#quick-start): install the master, install a worker node, then the CLI. To install step by step from a repository checkout, see [Install from source](install-from-source.md). Feature status and acceptance tests are tracked in [tasks.md](../tasks.md).

## Contents

1. [Concepts](concepts.md): the object model: Box, Workload, Revision, Instance, Volume, Service, Ingress, Operation.
2. [Master setup](setup-master.md): the installer, options, the system worker, identities, and enrollment tokens.
3. [Worker node setup](setup-worker.md): host prerequisites, the installer, options, and enrollment details.
   [Install from source](install-from-source.md): build `kt` and install the master, workers, and CLI by hand.
4. [Deploying a Box](deploy-box.md): writing a manifest, apply, status, [logs and `kt exec`](deploy-box.md#5-debug-an-instance), rollback, and delete.
   [Images from a private registry](private-registry.md): `imagePullSecrets`, node credentials, ghcr.io from CI, rotation, and troubleshooting.
5. [Networking and Services](networking.md): private Services, DNS, [Services shared between Boxes](networking.md#sharing-a-service-with-other-boxes), the host firewall, Ingress, and TLS from Kontiner Secrets. [Network internals](network-internals.md) shows the Linux commands underneath (`ip`, network namespaces, veth, routes, IP-in-IP, nftables).
6. [Observability](observability.md): logs (Loki), metrics (Prometheus), application metrics with OpenTelemetry, and the built-in Grafana dashboards.
7. [Lab failure tests](testing.md): load balancing, a lost worker, disk pressure, and a lost control plane.
8. [Lab deployment](lab.md): the topology and the steps to build a lab cluster from scratch.
9. [Certificates and rotation](certificates.md): worker identities, automatic renewal, the API, the CA, and public TLS.
10. [Rolling upgrades](upgrade.md): master/worker version rules, upgrade order, and rollback.
    [Backups](backup.md): daily encrypted copies of volumes and the master, and restoring them.
11. [Go SDK](sdk.md): the public Go client: apply, wait, Box/workload, nodes, operations.
12. [Plugin kinds](plugin-kinds.md): let a plugin add its own kind of Box member, and watch and report on its objects.
13. [Secrets and the Vault plugin](../DESIGN.md#secret-vault-dan-inisialisasi-ala-incus): design of the Secret store and the Vault External Secret Operator.

## MVP target topology

One master (API, scheduler, etcd), two Linux workers (agent, runc, Btrfs), one NGINX ingress, a private OCI registry, backup storage, and an observability stack (Prometheus, Loki, Grafana). Vault can be added as a Secret source through a plugin. The cluster is assumed to be mutually trusted and uses local Btrfs and HTTP(S).

etcd runs embedded in the master process by default. On the master host, the
installer also runs `master-worker-node`, reserved for system Boxes such as
monitoring and the Vault operator. Application workloads are scheduled on
regular workers. Stateful services keep their data on named Btrfs volumes.
