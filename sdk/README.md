# sdk — Go client

Public Go client for the Kontiner API (v1). Apply Box manifests, read Boxes, workloads, instances, and CronJobs, roll back, restart, delete instances and Boxes, list nodes, and get, wait for, or abort operations. This is the only importable (non-`internal`) package; keep its API stable.

```go
c, err := sdk.New(sdk.Config{Server: "https://203.0.113.10:6443", CACertPEM: ca, CertPEM: cert, KeyPEM: key})
res, err := c.Apply(ctx, manifest, sdk.ApplyOptions{})
res, err = c.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{})
```

Full guide: [`docs/sdk.md`](../docs/sdk.md).

## Key files

- `sdk.go` — client, config, errors
- `objects.go` — Box/workload/node/operation types
- `resources.go` — generic resource calls
- `secrets.go` — Secret calls
- `patch.go` — patch helpers
- `actions.go` — rollback, restart, delete, abort, and the instance and CronJob lists
- `incluster.go` — config for code running inside a Kontiner instance
- `example_test.go` — runnable examples shown in godoc

## Test

```sh
go test ./sdk
```
