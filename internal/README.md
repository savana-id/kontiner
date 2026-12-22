# internal

All Go packages that make up Kontiner. They are private to this module (Go's `internal` rule); the public client is [`sdk/`](../sdk).

Every package has a README and a package comment (`go doc ./internal/NAME`). Rough map:

| Area | Packages |
|---|---|
| CLI & clients | `cli`, `client`, `deploy`, `ghaction` |
| Control plane (master) | `master`, `api`, `store`, `operation`, `scheduler`, `cluster`, `enroll`, `ca`, `version` |
| Manifests & validation | `manifest`, `schema`, `quantity`, `cron` |
| Worker | `worker`, `agent`, `executor`, `runtime`, `image`, `volume`, `backup`, `instance`, `preflight`, `standalone` |
| Networking | `podnet`, `dns`, `service`, `ingress`, `traefik` |
| Secrets & bootstrap | `secret`, `secretenv`, `bootstrap`, `nocloud`, `registryauth` |
| Logs, exec, metrics | `logbuf`, `logship`, `logrelay`, `execstream`, `metrics`, `cgroupstat`, `monitoring`, `dashboards` |
| Scaling | `hpa`, `vertical` |
| Cross-package tests | `scenario` |

Architecture overview: [`DESIGN.md`](../DESIGN.md) and [`docs/concepts.md`](../docs/concepts.md).
