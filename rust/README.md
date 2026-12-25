# kt in Rust (in progress)

A port of Kontiner from Go. The Go code stays the released version until a part here is shown to behave the same.

| Part | State |
|---|---|
| `kt get` for the built-in kinds (`-o text`, `-o json`), `kt context`, `kt version` | Ported |
| `kt get -o yaml`, plugin objects, `kt describe`, and every command that changes something | Go only |
| Worker, master, SDK | Go only |

It reads the same `~/.kontiner/config.json` as the Go CLI.

```sh
cd rust
cargo test
cargo build --release   # target/release/kt
```
