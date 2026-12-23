# Go SDK

The `github.com/savana-id/kontiner/sdk` package is the public Go client for the Kontiner API. Other modules can import it, and it depends only on the Go standard library.

## API version

| SDK | API | Endpoint |
| --- | --- | --- |
| `sdk.APIVersion = "v1"` | `/api/v1` | a Kontiner master of the same or a newer version in the v1 series |

## Coverage

| Method | API | Identity |
| --- | --- | --- |
| `Apply(ctx, manifest, ApplyOptions)` | `POST /api/v1/apply` | operator, deployer |
| `WaitOperation(ctx, id, WaitOptions)` | `GET /api/v1/operations/{id}/result` (polling) | operator, deployer |
| `OperationResult(ctx, id)` | `GET /api/v1/operations/{id}/result` | operator, deployer |
| `GetOperation(ctx, id)` | `GET /api/v1/operations/{id}` | operator, deployer |
| `GetBox(ctx, name)`, `GetWorkload(ctx, box, workload)` | `GET /api/v1/boxes/{name}` | operator, deployer |
| `PatchWorkload`, `SetEnv`, `UnsetEnv`, `SetImage`, `Scale` | `PATCH /api/v1/boxes/{name}/workloads/{workload}` | operator, deployer |
| `Rollback(ctx, box, toRevision, ActionOptions)` | `POST /api/v1/boxes/{name}/rollback` | operator, deployer |
| `RestartWorkload(ctx, box, workload, ActionOptions)` | `POST /api/v1/boxes/{name}/workloads/{workload}/restart` | operator, deployer |
| `DeleteInstance(ctx, id, ActionOptions)` | `DELETE /api/v1/instances/{id}` | operator, deployer |
| `DeleteBox(ctx, box, ActionOptions)` | `DELETE /api/v1/boxes/{name}` | operator |
| `AbortOperation(ctx, id, reason)` | `POST /api/v1/operations/{id}/abort` | operator, deployer (its own applies) |
| `ListInstances(ctx)` | `GET /api/v1/instances` | operator, deployer (its Boxes) |
| `ListCronJobs(ctx)` | `GET /api/v1/cronjobs` | operator, deployer (its Boxes) |
| `ListBoxes(ctx)` | `GET /api/v1/boxes` | operator, deployer (its Boxes) |
| `ListWorkloads(ctx)` | `GET /api/v1/workloads` | operator, deployer (its Boxes) |
| `ListServices(ctx)` | `GET /api/v1/services` | operator, deployer (its Boxes) |
| `ListIngresses(ctx)` | `GET /api/v1/ingresses` | operator, deployer (its Boxes) |
| `ListVolumes(ctx)` | `GET /api/v1/volumes` | operator, deployer (declared by its Boxes) |
| `Logs(ctx, LogOptions)` | `GET /api/v1/logs` | operator, deployer (its Boxes) |
| `ListNodes(ctx)` | `GET /api/v1/nodes` | operator |

## Connecting

The API uses mutual TLS. The cluster CA verifies the server, and a client certificate from `kt master user create NAME --role operator|deployer` identifies the caller.

```go
cfg, err := sdk.ConfigFromFiles("https://203.0.113.10:6443", "ca.crt", "client.crt", "client.key")
c, err := sdk.New(cfg) // or sdk.Config{Server, CACertPEM, CertPEM, KeyPEM} / TLSConfig
```

- **Server.** Only `https://host[:port]`, with no path, query, or userinfo. Redirects are not followed.
- **TLS.** TLS 1.3 at minimum.
- **Timeout.** `Timeout` limits each HTTP request (default 30 seconds). How long to wait for an operation is limited by the caller's `context.Context`.
- **Retries.** Transport failures (network, TLS) are retried `Retries` times (default 2). API errors are never retried.

## Apply, then wait

```go
res, err := c.Apply(ctx, manifest, sdk.ApplyOptions{IdempotencyKey: "shop-" + commitSHA})
if err != nil { ... }
res, err = c.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{})
if err != nil { ... }                       // ctx ended, or an API error
if res.Phase != sdk.PhaseSucceeded { ... }  // Failed or Aborted: see res.Reason and res.Members
```

A complete, compiled example is in `sdk/example_test.go`.

- **`Apply`** returns at once with the rollout operation (`Pending`/`Running`). `Changed=false` means the manifest equals the current revision and no new revision was made.
- **`WaitOperation`** polls until `Succeeded`, `Failed`, or `Aborted`. A failed operation is not a Go error; check `Phase`. When the context ends, the last known result is returned together with the context error, and the operation keeps running on the master. Transport failures while polling are ignored and polling continues.

## Changing one workload

Change a single workload directly, without rebuilding the manifest. Each change becomes a new Box revision and runs as a normal operation: follow it with `WaitOperation`, and `kt rollback` still applies.

```go
res, err := c.SetEnv(ctx, "shop", "web", map[string]string{"LOG_LEVEL": "debug"}, sdk.PatchOptions{})
res, err = c.UnsetEnv(ctx, "shop", "web", []string{"LOG_LEVEL"}, sdk.PatchOptions{})
res, err = c.SetImage(ctx, "shop", "web", "registry.lab.example/web:1.4", sdk.PatchOptions{})
res, err = c.Scale(ctx, "shop", "web", 5, sdk.PatchOptions{})
// Any field of the Workload spec, as a JSON merge patch (RFC 7386):
res, err = c.PatchWorkload(ctx, "shop", "web", map[string]any{
	"resources": map[string]any{"limits": map[string]any{"memory": "512Mi"}},
	"files":     nil, // nil removes the field
}, sdk.PatchOptions{IfRevision: 7})
```

- **Instances are replaced gradually** when the change affects what runs in an instance: image, env, files, user, resources, volumes, readiness, init. Replacement follows the workload's rollout policy (default: one extra instance at a time, ready instances never below replicas).
- **Replicas restart nothing**: it only adds or stops instances. The same goes for `scaling`, `rollout`, and `progressDeadline`.
- **No change** (`Changed == false`): no new revision and nothing restarts.
- **Concurrent changes.** `IfRevision` makes the change fail (`ErrPrecondition`) if the Box has moved to another revision. `SetEnv` and `UnsetEnv` use it automatically so variables changed by someone else are not overwritten; retry the call if it fails.
- The patch result is validated like a manifest (`ErrInvalid` with `Problems`). A deployer can only change Boxes it is allowed to; system Boxes only by an operator.
- The API: `PATCH /api/v1/boxes/{box}/workloads/{workload}` with a JSON merge patch body, and the optional headers `If-Match: REVISION` and `Idempotency-Key`.

## Roll back, restart, delete

```go
res, err := c.Rollback(ctx, "shop", 0, sdk.ActionOptions{})            // 0: the last successful revision
res, err = c.RestartWorkload(ctx, "shop", "web", sdk.ActionOptions{})  // like kt rollout restart
res, err = c.DeleteInstance(ctx, "shop-web-1a2b3c4d", sdk.ActionOptions{})
res, err = c.DeleteBox(ctx, "shop", sdk.ActionOptions{})               // operator only; Volumes stay
op, err := c.AbortOperation(ctx, res.OperationID, "wrong image")
```

- **Each is an operation.** Follow `res.OperationID` with `WaitOperation`, as after `Apply`. A rollback and a restart record a new Box revision.
- **`DeleteInstance`** replaces the instance like a rolling update: the new one is ready before the old one stops (an instance with volumes stops first). For a CronJob run it only stops the run, and a finished run is removed from the CronJob's history. `OperationID` is empty when no new operation started: for a CronJob run, and when an operation already running for the Box does the replacement.
- **`AbortOperation`** fails with `ErrConflict` once the operation has ended, and for a Box delete, which cannot be aborted. A deployer may only abort its own applies.
- **Retries** are safe: like `Apply`, each call sends an idempotency key, random unless `ActionOptions.IdempotencyKey` sets one.

## Instances and CronJobs

```go
ins, err := c.ListInstances(ctx)  // every instance, CronJob runs included
cjs, err := c.ListCronJobs(ctx)   // schedule, next run, and recent runs with their outcome
for _, r := range cjs[0].Runs {
	if r.Phase == sdk.RunFailed { log.Printf("%s/%s run %s: %s", cjs[0].Box, cjs[0].Name, r.Instance, r.Reason) }
}
```

- An `Instance` of a finished CronJob run shows the run's outcome as its `Phase`: `Succeeded` or `Failed`.
- `Instance.Reason` (why an instance failed, from `GetBox` and `GetWorkload`), `Instance.IP`, `Instance.Box`, and `Instance.CreatedAt` (from `ListInstances`) are filled when the API reports them.
- A deployer only sees the Boxes it may use.

## Lists

`ListBoxes`, `ListWorkloads`, `ListServices`, `ListIngresses`, and `ListVolumes` return what the matching `kt get` shows, for all Boxes at once:

```go
boxes, err := c.ListBoxes(ctx)
for _, b := range boxes {
	if b.Ready < b.Instances { log.Printf("%s: %d of %d ready", b.Name, b.Ready, b.Instances) }
}
```

`GetBox` and `GetWorkload` have the details of one.

## Logs

```go
l, err := c.Logs(ctx, sdk.LogOptions{Box: "shop", Workload: "web", Since: 10 * time.Minute})
for _, x := range l.Lines { fmt.Println(x.Time, x.Instance, x.Stream, x.Text) }
for _, e := range l.Errors { log.Printf("%s on %s: %s", e.Instance, e.Node, e.Message) }
```

- **What to read:** a `Box`, a `Workload` of a `Box`, or one `Instance`. Lines of all its instances come merged, oldest first.
- **Which lines:** the newest `Limit` lines of each instance (default 100, at most 1000), and with `Since` only those newer than that.
- **Check `Errors`.** An instance whose node is down is listed there, and the call still succeeds with the other instances' lines.
- **Recent logs only.** They come from the workers, for instances the cluster still lists. Older history is in Loki ([Observability](observability.md)). There is no streaming call: to follow a log, call `Logs` again with a short `Since`, and skip the lines you have.

The master's optional public listener serves only `ListBoxes` and `ListNodes` of these.

## Plugin kinds

A plugin that owns a kind watches its objects in every Box with `Watch`,
which calls a function with the full list at the start, after each change,
and at least every 25 seconds, and reports each object's status with
`SetObjectStatus`. `ListKinds`, `GetKind`, `ListObjects`, and
`WatchObjects` are the underlying calls. See [Plugin kinds](plugin-kinds.md)
and `Example_watchPluginKind` in `sdk/example_test.go`.

## Idempotency keys

Every `Apply` sends an `Idempotency-Key` header of at most 128 characters.

- **No key from the caller.** The SDK creates a random key and uses it for every retry of that call. A request that reached the master before the connection dropped is not applied twice.
- **Retries across processes.** For retries across processes or CI jobs, pass your own stable key (for example from the commit SHA). The same key with the same manifest returns the same operation. The same key with a different manifest is rejected with `ErrConflict`.
- **Scope.** A key applies per calling identity.

## Errors

API errors have the type `*sdk.APIError` (`Status`, `Code`, `Message`, `Problems`) and match sentinels with `errors.Is`:

| Sentinel | API code | Example |
| --- | --- | --- |
| `ErrInvalid` | `invalid` (400) | invalid manifest; every problem is in `Problems` |
| `ErrUnauthenticated` | `unauthenticated` (401) | no valid client certificate |
| `ErrForbidden` | `forbidden` (403) | a deployer calls `ListNodes`, or a Box outside its permissions |
| `ErrNotFound` | `not_found` (404) | the Box, workload, or operation does not exist |
| `ErrConflict` | `conflict` (409) | another operation is running on the Box, or a key was reused for a different request |
| `ErrPrecondition` | `conflict` (412) | the Box changed since `PatchOptions.IfRevision`; also matches `ErrConflict` |
| `ErrIncompatible` | `incompatible_version` (409) | incompatible version |

Failures to reach the API have the type `*sdk.TransportError`, returned once the retries run out.
