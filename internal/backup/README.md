# internal/backup

Encrypted backups of volumes and the master's state in an S3-compatible bucket (`kt backup`). User guide: [`docs/backup.md`](../../docs/backup.md).

## Key files

- `config.go` — `/etc/kontiner/backup.env`
- `bucket.go` — object names, the S3 client, which copies are kept
- `archive.go` — tar, zstd, and age
- `backup.go` — snapshot, upload, and restore

## Test

```sh
go test ./internal/backup
```
