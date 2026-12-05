# agent-mesh

Go (`make build`, `make test`, `make race`, `make crosscheck`, `make install`).

## Non-obvious invariants

- **Two keys per node (`internal/ident`):** DERP admits one connection per public key, so serving (`Server`) and dialing (`Client`) use separate keys.
- **Tunnel-derived attribution:** Verify inbound `from` against `conn.RemoteAddr()` (`ident.Addr(clientPub)`), never trust envelope claims alone.
- **macOS installs:** Use `make install` (atomic rename), never `cp` over `~/.local/bin/mesh` — in-place overwrites invalidate macOS code signatures and SIGKILL on exec.
- **Verification:** Run `go test -race ./...` and `./demo/smoke.sh` (real tailcat tunnels) before shipping message-path changes.
- **Git (`main`):** Run `make hooks` once per clone. Never force-push `main`; rebase unpushed work on `origin/main` if behind.
