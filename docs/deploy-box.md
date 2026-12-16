# Deploying a Box

**Status**: The manifest format, validation, `kt apply` (`--dry-run`, `--wait`, `--output json`), `operation get|wait|abort`, `get KIND [NAME]` and `describe KIND NAME` for every kind (`-o text|json|yaml`), `rollback box`, `delete box`, `volume create`, and the master's rollout controller (Workloads, Service readiness, Ingress acknowledgement) are available (✅). Workers and the ingress controller use the assignment, instance status, and ingress config/ack APIs. The ingress controller is Traefik, installed with `kt setup traefik` (see [Networking](networking.md#ingress-public-and-tls)); without Traefik, the rollout of a Box with an Ingress waits for the ingress acknowledgement.

A Box is the deploy unit: one bundle that groups Volumes, Workloads, Services, and Ingresses so they are applied, rolled back, and deleted together. See [Concepts](concepts.md#box) for the scope of a Box.

## 1. Volumes

A Volume listed as a Box member is created automatically on `kt apply`: if it does not exist on any node yet, the master picks a node for the workload that mounts it, asks the worker on that node to create the volume, then places the workload once the worker reports the volume (a few seconds). While it waits, `kt describe box` shows "waiting for volume ... to be created". If the volume already exists, the workload is placed on the node that owns it.

Volumes have their own lifecycle: they stay when the Box is deleted, and the next apply uses the same volume. To choose the node yourself, create the volume first:

```sh
kt volume create notes-data --node worker-a --wait
kt get vol      # STATUS "Creating on worker-a", then "Ready"
```

The same name on another node is rejected (409).

## 2. Write the manifest

One `notes.yaml` file with the Box document followed by its members.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata:
  name: notes
spec:
  members:
    - { kind: Volume, name: notes-data }
    - { kind: Workload, name: notes }
    - { kind: Service, name: notes }
    - { kind: Ingress, name: notes }
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata:
  name: notes
spec:
  image: registry.lab.example/notes:1.0
  replicas: 1
  resources:
    requests: { cpu: 250m, memory: 128Mi }
    limits: { cpu: 500m, memory: 256Mi, pids: 128 }
  volumes:
    - { name: notes-data, mountPath: /var/lib/notes }
  readiness: { path: /ready, port: 3000 }
  init:
    profile: web-defaults
    command: ["/app/notes", "prepare"]
    timeout: 30s
  secrets:
    - { ref: kv/notes, mountPath: /run/secrets/notes }
  scaling: { mode: verticalRecommend }
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: notes
spec:
  workload: notes
  protocol: http
  port: 8080
  targetPort: 3000
---
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata:
  name: notes
spec:
  host: notes.lab.example
  path: /
  service: notes
  tlsRef: notes-tls        # a Secret of this Box with the keys tls.crt and tls.key
```

### Process user

Workloads run without Linux capabilities. The process uses the image's `USER`, or root inside the user namespace if the image does not set one. Root without capabilities cannot switch users. So images that start as root and then drop privileges themselves with `gosu`, `su-exec`, or `setpriv` fail at start. Examples are the official Redis, Postgres, and MySQL images, which usually exit with code 127 or 1. Set the user directly in the Workload:

```yaml
spec:
  image: docker.io/library/redis:7-alpine
  user: redis          # a name, uid, name:group, or uid:gid from the image's /etc/passwd and /etc/group
```

A new volume takes the owner and mode of the mount path's directory in the image. In the image above, `/data` is already owned by `redis`.

### Env and config files

```yaml
spec:
  env:
    - { name: LOG_LEVEL, value: info }      # overrides the image's value with the same name
    - { name: DATABASE_HOST, value: postgres.shop }
  files:
    - path: /etc/notes/notes.conf           # mounted read-only
      content: |
        listen = 0.0.0.0:3000
```

- `env` adds environment variables on top of the image's env; for the same name, the Workload's value wins. Names are letters, digits, and `_` (not starting with a digit), at most 128 entries and 64 KiB.
- `files` mounts small read-only files in every instance, at most 64 files and 256 KiB per Workload, and never inside a volume mount.
- Changing `env` or `files` is a spec change: instances are replaced through a normal rollout.
- Both are stored in the Box revision and are readable by anyone who may read that Box. Use `secrets:` for Secret references once KON-3.6 is available. Values from Vault will come in through the KON-3.8 plugin.

### Command and args

`command` replaces the image's `ENTRYPOINT` and `args` replaces its `CMD`. If only `command` is set, the image's `CMD` is ignored too.

```yaml
spec:
  image: registry.lab.example/notes:1.0
  command: [/app/notes]
  args: [serve, --port, "3000"]
```

### CronJob

A CronJob runs one run-to-completion instance on a cron schedule. A run succeeds when its process exits with code 0. List it as a Box member like a Workload.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: notes}
spec:
  members:
    - { kind: Workload, name: notes }
    - { kind: CronJob, name: cleanup }
---
apiVersion: kontiner.io/v1alpha1
kind: CronJob
metadata: {name: cleanup}
spec:
  schedule: "0 2 * * *"          # minute hour day-of-month month day-of-week; also @hourly, @daily, @weekly, @monthly
  timeZone: Asia/Jakarta         # default UTC
  concurrencyPolicy: Forbid      # Forbid (default) | Allow | Replace
  startingDeadline: 5m           # default 5m
  activeDeadline: 1h             # default 1h
  history: 3                     # default 3, at most 20
  suspend: false
  job:
    image: registry.lab.example/notes:1.0
    command: [/app/notes, cleanup]
    env:
      - { name: DATABASE_HOST, value: postgres.notes }
    resources:
      requests: { cpu: 100m, memory: 64Mi }
```

- **Schedule.** The master computes the schedule. A new CronJob does not run right away; it waits for the next scheduled time. If several times are missed (for example while the master is down), only the last one runs, and only if `startingDeadline` has not passed. The rest are recorded as `Skipped`.
- **Placement.** Each run is placed like a Workload instance, by its CPU and memory requests. If no node fits yet, the master retries every round until `startingDeadline`. The reason shows in the NEXT column of `kt get cronjobs`.
- **Overlap.** `Forbid` skips a new run while the previous one is still running, `Allow` runs both, and `Replace` stops the old one.
- **Time limit.** A run that exceeds `activeDeadline` is stopped and recorded as `Failed`. There are no retries; the next run follows the schedule.
- **History and logs.** Finished runs stay recorded, with their logs, until they exceed `history` per outcome (succeeded, failed). See them with `kt get cronjobs`, `kt get instances --box notes`, and `kt logs wk cleanup` or `kt logs ins ID`.
- **Changes.** Changing a CronJob with `kt apply` applies to the next run; a run in progress is left to finish. A Workload rollout does not touch CronJob runs. Removing a CronJob from the Box stops its runs and deletes its history.
- **Limits.** `job` is a Workload spec without `replicas`, `volumes`, `readiness`, `init`, `scaling`, `rollout`, and `progressDeadline`. Volumes are not supported yet because a volume may only have one writer. A CronJob must not have the same name as a Workload in the same Box. Runs use the Box network, so they can reach `WORKLOAD.BOX`.

## 3. Apply

```sh
kt apply -f notes.yaml --dry-run   # validate without changes
kt apply -f notes.yaml --wait      # rollout Volume → Workload → Service → Ingress
```

A Box apply returns one operation ID that aggregates the operations of each member. `--wait` waits for the result; a CLI timeout does not cancel the operation. Keep watching with `kt operation wait OP_ID`.

The manifest is fully validated on the client before it is sent, and again on the master. Misspelled fields are rejected, not ignored, and every problem is reported at once.

### How a rollout works

Members are converged in order: Volume, Workload, Service, then Ingress. The operation is `Succeeded` only once every member is ready:

| Member | Ready when |
| --- | --- |
| Volume | it exists (its lifecycle is separate from the Box) |
| Workload | every replica of the target revision is `Ready`, and no old instance is left |
| Service | at least one ready endpoint from the target revision |
| Ingress | the ingress controller has applied (acked) the configuration generation that routes the Ingress to ready backends of the target revision |

- **Workloads without volumes.** Controlled by `rollout.maxSurge` (default 1) and `rollout.maxUnavailable` (default 0):
  ```yaml
  spec:
    rollout: { maxSurge: 1, maxUnavailable: 0 }
    progressDeadline: 10m   # default 10m, 30s–24h
  ```
  - The number of instances, including those stopping, never exceeds `replicas + maxSurge`.
  - Ready instances never drop below `replicas - maxUnavailable`. Instances that are stopping or not ready yet count as unavailable.
  - With the defaults, if there is not enough capacity to surge, the rollout **waits** and fails at the deadline with the reason "no capacity to surge". Instances are not taken down.
  - `maxUnavailable: 1` allows replacing one at a time without surge room. On a single-replica workload, that means downtime.
- **Workloads with volumes (single writer).** The old instance is stopped first. The new instance is scheduled to the node that owns the volume only after there is **proof**: the worker reports `Stopped` with the volume unmounted, or proof of stop accepted at unfence covers the instance and its volume. A fenced flag or a lost node alone is **not** proof.
- **Instances with the same spec are kept.** An instance whose Workload spec is identical to the target counts as current, whatever revision created it. An apply that only changes a Service/Ingress, or a rollback to what is already running, restarts nothing.
- **Failure and abort restore.** Causes of failure: a target-revision instance is `Failed`, a replica cannot be scheduled with no way forward, or the deadline passes. On failure or abort, the controller converges the Box back to the **last successful revision** with the same rules, including restarting old instances that were stopped. The operation then ends `Failed`/`Aborted` with a reason, for example "…; restored revision 2 (last successful)". Without an earlier successful revision, the Box's instances are stopped.
- **Desired vs. actual.** A failed revision stays recorded as the desired state. `kt describe box NAME` shows the desired revision, the last successful revision, the latest operation, and the actual instances. To bring them in line, run an explicit rollback: `kt rollback box NAME [--to-revision N] --wait`. A rollback is recorded as a new revision with that revision's contents.
- **Deleting a Box.** `kt delete box NAME [--wait]` (operator role only) removes the desired state at once, so the Box disappears from `get boxes` and its routes are withdrawn. If the Box has an Ingress, instances are stopped only after the ingress acknowledges a configuration without those routes. Volume-backed instances are forgotten only after the worker confirms the volume is released. Volumes remain, and so does the revision history: the next `apply` for the same name continues the revision numbers. A delete cannot be aborted; to bring the Box back, apply it again once the delete has finished.
- **Effect of abort on the desired state:** an abort, even while still `Pending`, does not undo recording the revision. The Box record still points at the aborted revision, while the last successful revision is what runs. Use `rollback box` to bring them in line.
- **Revisions are bound to operations:** each apply operation stores the revision it rolls out (`ref`, for example `notes@4`). `operation wait` and the Action show that revision even if another apply was recorded after it.
- **Idempotency keys** are bound to the bundle digest and the caller's identity. A retry with the same key and contents returns the same operation. The same key with different contents is rejected (409). Another caller's key is never treated as a replay.
- **Master crash during an apply:** the revision history is written first, then the Box record, then the operation binding. A retry with the same key finishes an interrupted apply. Without a retry, an operation not bound to a revision is failed by the controller after 1 minute. Revision numbers are never reused.
- **Worker status** is stored inside its assignment record with compare-and-swap. Status is only accepted for instances on that node with the same placement generation. The controller trusts it only when it is reported at the node's current fence epoch and the node is not fenced. Other reports are rejected and the agent must stop that instance.
- **No continuous self-healing yet:** the controller only works inside operations. An instance that dies after a successful rollout is not replaced automatically yet.

Only one operation per Box may run at a time. A second apply is rejected (code 5) until the first operation finishes or is cancelled with `kt operation abort OP_ID`. An apply with identical contents creates no new revision, but still creates an operation so the Box is converged. Every apply carries a random `Idempotency-Key`. Network failures are retried with the same key, so nothing is applied twice.

## 4. Check the status

```sh
kt describe box notes      # ✅ desired revision, last successful, actual instances
kt describe wl notes       # ✅ one workload: spec, status, instances (-o yaml|json)
kt operation get OP_ID     # ✅ progress and failure reason
```

## 5. Debug an instance

Logs and commands target instances. List their IDs, workers, and addresses
first:

```sh
kt get inst -b notes       # instances of the notes Box (-w NAME: one Workload)
```

### Logs

`kt logs` shows recent logs straight from the workers, through the master. It
needs no Loki and no `sudo` on the worker.

```sh
kt logs notes                      # every instance of the Box, lines prefixed with [INSTANCE]
kt logs wk notes                   # every instance of one Workload
kt logs ins notes-notes-1a2b3c4d   # one instance
kt logs notes --since 10m --limit 50
kt logs notes -f                   # follow new lines until Ctrl-C
```

By default it shows the latest 100 lines per instance (`--limit`). Logs of
instances that are gone, retention, and Loki are covered in
[Observability](observability.md#logs).

### Run a command inside an instance

```sh
kt exec notes-notes-1a2b3c4d -- cat /etc/resolv.conf
kt exec notes-notes-1a2b3c4d -- wget -qO- http://api:8080/healthz
kt exec --timeout 2m pg-primary-0a1b2c3d -- psql -U postgres -c 'select 1'
```

`kt exec [--timeout 30s] ID -- COMMAND [ARG...]` runs a command inside a
running instance, on any worker, then prints its stdout and stderr. `kt`
exits with that command's exit code, so it works in scripts.

### Open a shell inside an instance

```sh
kt exec -it notes-notes-1a2b3c4d -- sh        # or bash, if the image has it
kt exec -it pg-primary-0a1b2c3d -- psql -U postgres
kt exec -i pg-primary-0a1b2c3d -- psql -U postgres < seed.sql
```

With `-i` (`--stdin`), `-t` (`--tty`), or both (`-it`), the session is
interactive. Input and output stream both ways until the command exits, and
`kt` then exits with its exit code.

- **`-t`** runs the command on a terminal. Your terminal switches to raw
  mode, so Ctrl-C, Ctrl-D, and Tab go to the remote command. Window resizes
  are passed through, and `TERM` is copied. Leave the shell with `exit` or
  Ctrl-D. If standard input is not a terminal (a pipe or a file), `kt` warns
  and runs without one.
- **`-i`** sends standard input. Without `-t`, stdout and stderr stay
  separate, and Ctrl-C ends the session and stops the remote command.
- **No time limit:** `--timeout` does not apply. The master ends a session
  after 30 minutes with no input or output, or when either side disconnects,
  and the worker then stops the command.
- **Workers must run this release or later.** An older worker refuses with
  "does not support interactive exec". Upgrade it with `install.sh`.

### How `kt exec` works

- **How it runs:** like `kt logs`, the request goes through the master. The
  worker picks it up with a long poll and runs `runc exec` in the container's
  namespaces, as the container process's user and in its working directory.
- **Without `-i`/`-t`** there is no terminal and no stdin. The command
  runs to completion, for at most `--timeout` (default 30s, at most 10m).
  Output is limited to 320 KiB per stream.
- **Options go before the instance ID.** Everything after `--` is the command.
- **Access:** only operator identities may use it. The master logs every
  exec (`audit: exec in ...`), and logs each interactive session when it
  starts and when it ends (`audit: exec session ...`).
- **The command must exist in the image.** Minimal images (distroless,
  `scratch`) often have no shell or tools.

## 6. Rollback and delete

```sh
kt rollback box notes --wait   # ✅ return every member to the last successful revision
kt delete box notes            # delete Workloads/Services/Ingresses; Volumes remain
```

To delete data, delete the volume explicitly: `kt volume delete notes-data`.

## Deploying from CI

Copy the [deploy workflow](../examples/github-actions/deploy.yml) to `.github/workflows/deploy.yml` in the application repo. Keep the Box manifest in `deploy/box.yaml`, with an image already published to a registry the Kontiner nodes can reach. Every push to `main` runs the deploy and waits for the rollout result.

Create a `production` environment in GitHub and fill in the four secrets from the example below. For GitHub-hosted runners, `KONTINER_SERVER` must be an HTTPS URL reachable from the runner. For an internal API, use a self-hosted runner that can reach it. A self-hosted runner can also use the `context` input, configured on the runner host, instead of the four connection inputs.

```yaml
- id: deploy
  uses: savana-id/kontiner@v0.1.13
  with:
    kontiner-version: v0.1.13        # the Kontiner release to run, must be explicit
    manifest: deploy/box.yaml
    server: ${{ secrets.KONTINER_SERVER }}
    ca-cert: ${{ secrets.KONTINER_CA_CERT }}
    client-cert: ${{ secrets.KONTINER_CLIENT_CERT }}
    client-key: ${{ secrets.KONTINER_CLIENT_KEY }}
    timeout: 10m
```

The action is tested on GitHub runners against a Kontiner master with simulated agents. The manifest for the test lab is in [examples/github-actions/box.yaml](../examples/github-actions/box.yaml).

How the action works:
1. Downloads `kt` and `kontiner-deploy` for the runner's architecture (amd64 or arm64) from the `kontiner-version` release.
2. Verifies both against that release's `SHA256SUMS`. Nothing runs before the checksums match.
3. Checks that `kt version` equals the requested version.
4. Runs `kt apply -f <manifest> --wait --output json`.

Step outputs:
- `operation-id`
- `box`
- `status`: `Succeeded`, `Failed`, `Aborted`, `Running` (on timeout), or `Error`
- `timed-out`

The action also writes a table of member status to the job summary.

Each run uses a fresh temporary directory (`mktemp -d`), so self-hosted runners never reuse binaries from an earlier job. The action's last step (`if: always()`) deletes that directory.

Text from the CLI and API is printed between `::stop-commands::` markers with a random token. So that text can never become a workflow command, such as `::error::` or `::add-mask::`.

| Input | Required | Description |
| --- | --- | --- |
| `manifest` | yes | Path to the Box manifest |
| `kontiner-version` | yes | An explicit release tag, for example `v0.1.13`. `latest` is rejected. |
| `server` | yes, unless `context` | `https://` URL of the API |
| `ca-cert`, `client-cert`, `client-key` | with `server` | PEMs from secrets. See how to issue them below the table. |
| `context` | no | A CLI context already configured on a self-hosted runner |
| `timeout` | no | Default `15m`. A timeout does not cancel the operation. The step fails, `operation-id` is still set, and a hint to run `kt operation wait <ID>` is shown. |
| `download-url` | no | An `https://` mirror of the release assets, for example for runners without GitHub access. Its contents are still verified against `SHA256SUMS`. A `file://` mirror is only for tests or trusted runners, and must be allowed with the env var `KONTINER_TRUSTED_FILE_MIRROR=true`. |

Issuing CI credentials:

```sh
kt master user create github-ci-hello --role deployer --box hello --valid-for 168h --out ci/
```

- `--box` (repeatable) limits the identity to those Boxes. The identity cannot apply, view, roll back, or see operations of other Boxes (the API answers 403/404). Without `--box`, the identity applies to every Box; that is only good enough for a lab.
- Deployer certificates are valid for 30 days by default, which suits a lab. For production CI, use a shorter lifetime (`--valid-for`, between 1h and 8760h) and `--box`.
- Replace both client secrets before the certificate expires.
- The deployer role can only apply, view apply operations, and cancel its own operations.
- The three PEMs are written to a private temporary directory (0700/0600), deleted afterwards, and never appear in arguments or logs.

Use a per-Box `concurrency` group in the workflow. That way the next push waits instead of failing with code 5 because another operation is still running.

### Publishing the action to the Marketplace

Use a `vX.Y.Z` release that has `action.yml` at the root and has passed **Action e2e**. In [GitHub Releases](https://github.com/savana-id/kontiner/releases), open the release form for that tag, select **Publish this Action to the GitHub Marketplace**, then choose the **Deployment** category. The repo owner's account must accept the Marketplace Developer Agreement, and publishing requires two-factor authentication. [GitHub Marketplace documentation](https://docs.github.com/en/actions/how-tos/create-and-publish-actions/publish-in-github-marketplace)

Once `v1` has been promoted, calling the action from the root uses `uses: savana-id/kontiner@v1` with the same inputs as above. Use the release's commit SHA as the ref to pin the action version permanently.

- A `vX.Y.Z` release tag publishes the CLI and `kontiner-deploy` binaries with `SHA256SUMS` (`release.yml`).
- The `v1` tag is a moving tag for the action. It does not trigger a binary release.
- Configure **Required reviewers** on the `action-release` environment in the repo settings before the first promotion. Then run **Promote action tag** (`promote-action.yml`) with `release: vX.Y.Z`. Once approved, the workflow:
  - rejects pre-releases,
  - checks that the release has all five assets (two `kt`, two `kontiner-deploy`, `SHA256SUMS`),
  - checks that `action-e2e` is green on that tag's commit,
  - and only then moves `v1`.

A change that breaks the action's inputs or outputs means `v2`.

### The `kt apply --wait --output json` contract

Defined in `internal/deploy`; the `apply` implementation must follow it:

| Exit code | Meaning | JSON on stdout |
| --- | --- | --- |
| 0 | Operation `Succeeded` | yes |
| 1 | Operation `Failed` or `Aborted` | yes |
| 2 | Invalid manifest or arguments; nothing applied | no |
| 3 | `--timeout` ran out; the operation keeps running | yes (the `phase` at that moment) |
| 4 | API unreachable or authentication failed | no |
| 5 | Another operation is running on this Box; nothing applied | no |

```json
{"operationId":"op-7","box":"notes","revision":4,"phase":"Succeeded","reason":"",
 "members":[{"kind":"Workload","name":"notes","phase":"Succeeded","reason":""}]}
```
