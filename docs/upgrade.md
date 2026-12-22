# Rolling upgrades

**Status**: The version compatibility rules are enforced at enrollment and
when an agent reconnects (`internal/version`, `internal/master`). The node
commands (`cordon`, `drain`, `uncordon`) and the capacity checks follow the
design and wait on the master API.

## Version rules

`kt version` ✅ shows the binary's version. Master and workers:

- must share the same **major** version;
- a worker may lag the master by **at most one minor version**;
- a worker **must not be newer** than the master;
- patch versions are free.

For example, with a 1.4.x master, 1.3.x and 1.4.x workers are accepted, while
1.2.x, 1.5.x, and 2.x are rejected. As a result, the master is always upgraded
first, and a cluster must never skip more than one minor version at a time.

The master rejects enrollment from incompatible workers. A worker that
reconnects with an incompatible version, for example because it was upgraded
past the master, has its version recorded and is cordoned at once so it gets
no new assignments.

## Order

1. **Backup.** Take an etcd snapshot and test a restore in a separate
   environment before upgrading the control plane.
2. **Master.** Upgrade the master, then check that the API is healthy and that
   `kt get nodes` lists every worker. Workers one minor version behind keep
   running.
3. **Workers, one node at a time.** Repeat for each worker.

For hosts installed with the service installer, use `kt upgrade`:

```sh
sudo kt upgrade      # on the master host first, then on each worker, one at a time
```

- **On the master** it installs the latest release. It backs up the state to
  `/var/backups/kontiner-master` first and stops if that fails, and it refuses a
  release that a worker of the cluster could not work with.
- **On a worker** it installs the master's version, never a newer one.
- It asks before it changes anything (`--yes` skips that), then waits until the
  node reports the new version to the master. If it does not, it prints how to go
  back.
- Every container on the host restarts. Drain a worker first (below) if other
  workers can take over its instances.
- `--version vX.Y.Z` picks a release, also an older one. Pass `--no-firewall` if
  you installed with it.
- The backup covers the state only. Keep separate copies of the CA, the tokens,
  and the Secret key ([Backup and recovery](setup-master.md#backup-and-recovery)).

`kt upgrade` needs a version that has it on the host. From an older one, or
without it, rerun `install.sh master` with
the new tag and the same address. This restarts the master bundle and the
system worker. On each application host, rerun `install.sh worker` with the new
tag once the node is ready to be upgraded. The installer reuses the stored
identity, so a new token is only needed for workers that have not joined yet.
[Install the master](../README.md#1-install-the-master) · [Install a worker node](../README.md#2-install-a-worker-node)

## Upgrading one worker

1. **Check spare capacity.** Make sure the other workers can take this node's
   stateless replicas, including disk space. If not, add capacity first. Never
   start a drain that cannot finish.
2. **Cordon:** `kt node cordon w1`. No new placements, and running instances
   stay up.
3. **Drain:** `kt node drain w1 --wait`. Stateless replicas are replaced on
   other nodes (the replacement becomes ready before the old one stops).
   Instances with volumes stay on this node with their data and show as
   *blocked*: leave them if a short downtime while the agent restarts is
   acceptable. Moving volumes from the CLI comes in KON-2.5.
4. **Upgrade the binary** and restart the agent (`sudo kt upgrade` does both). The agent reports its version
   when it reconnects. If it is rejected, fix the version and do not uncordon.
5. **Verify:** `kt version` on the host, `kt get nodes`, a passing preflight,
   and the `kontiner_agent_up` metric at 1 on the cluster dashboard.
6. **Uncordon:** `kt node uncordon w1`. Wait for workloads to settle (the
   Workload and instance dashboards, with no failing probes) before moving on
   to the next worker.

## Rollback

If a worker misbehaves after an upgrade, keep it cordoned, reinstall the
previous binary version (still compatible, because it is one minor behind),
and verify again. Rolling the master back to the previous minor version is
allowed as long as no worker has already been upgraded past it. If one has,
that worker is rejected and cordoned until it is downgraded too.
