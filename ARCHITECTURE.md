# Architecture

## Planes

- **Control plane (`internal/hub`, TCP port `7010`):** Resolves peer names to tailcat `ConnBlob`s and pushes live rosters. Embedded inside the founding node's daemon by default (standalone `mesh hub` optional). Never carries message traffic; nodes cache rosters on disk so existing peers keep talking if the coordinator is down.
- **Data plane (`internal/node`, TCP port `7020`):** Direct peer-to-peer WireGuard tunnels via `github.com/tailscale/tailcat` (v0.4.0) with NAT traversal and encrypted DERP fallback. Newline-delimited JSON envelopes (`internal/wire`), capped at `2 MiB` per frame.

## Key invariants

1. **Two keys per node (`internal/ident`):** DERP relays allow one connection per public key. Each node persists separate `Server` (tunnel address / `ConnBlob`) and `Client` (dialer identity) keys. Dialing the coordinator reuses the live hub `tailcat.Client` to avoid DERP self-eviction.
2. **Tunnel-derived attribution:** A peer's tunnel IPv6 address derives from its `Client` public key (`fd7a:115c:a1e0::/48` + low 80 bits, `ident.Addr`). Inbound `from` fields are verified against `conn.RemoteAddr()`.
3. **Dual-key binding (`internal/hub`, `internal/policy`):** Hub claims and peer TOFU pinning bind both `ServerPub` (fingerprint shown by `mesh id`) and `ClientPub` (proven by WireGuard), with cross-name uniqueness enforced at the hub.
4. **Coordinator allowlisting:** Tailcat's `AllowedClients` is per-tunnel, not per-port. Plain nodes allowlist known peer `ClientPub` keys before `Server.Start()`. Coordinators do not allowlist tunnels so new nodes can reach port `7010` to join; port `7020` still drops unknown callers and port `7010` requires the constant-time-checked join secret.
5. **Pinned DERP region + daemon start time:** Nodes measure and pin a public DERP region on first start so invites remain stable across restarts. Roster entries carry `Started` timestamps so peers invalidate stale cached tunnels when a node restarts at the same address.
6. **Authority check order (`internal/policy`):** Identity/key match → block check → per-peer token bucket rate limit → `MayAsk` check. `mailbox`/`notify` start open for `ask`; `exec`/`webhook` start closed except for the mesh coordinator.
7. **Atomic durable state (`internal/config`):** Keys, configs, policies, rosters, spools, and read cursors write via unique temp file + `fsync` + `rename` (`0600`).
8. **No task model:** The mesh moves envelopes (`tell`, `ask`, `file`, `chunk`, `done`, `error`, `ack`) with opaque `thread`, `type`, and `data` fields. Workflow/task conventions live above the transport.

## Package layout

| Package | Responsibility |
|---|---|
| `cmd/mesh/` | Single static binary: CLI subcommands, stdio MCP server (`mcp`), embedded skill & guide |
| `internal/wire/` | Envelope schema, ID validation, bounded newline-JSON framing |
| `internal/ident/` | Dual-key identity persistence, `Info` roster records, `Addr` derivation |
| `internal/config/` | Paths, node/group name validation, invite encoding, DERP region picker, atomic writes |
| `internal/hub/` | Control plane: name claims, session liveness, non-blocking coalescing roster broadcasts |
| `internal/node/` | Daemon: tailcat server/client cache, tunnel handler, attachments, inbox/audit, relay watchdog, Unix control socket |
| `internal/adapter/` | Inbound `ask` handlers: `Mailbox`, `Exec` (process-group isolated), `Webhook`, `Notify` |
| `internal/policy/` | TOFU key pinning, allow/deny/block rules, per-peer token bucket rate limiter |
| `internal/spool/` | Per-peer sender-side disk queue for offline `tell` delivery |
| `internal/pair/` | LAN multicast discovery, Knock & Approve (X25519 + 4-digit SAS), LAN code pairing (X25519 + argon2id), and phone-bridged Reverse QR |
| `internal/connect/` | Safe auto-registration with local agent harnesses |
| `internal/service/` | `launchd`, `systemd`, and Windows Task Scheduler backends |

## Build & verify

```sh
make build            # build ./bin/mesh
make install          # atomic install to ~/.local/bin/mesh (preserves macOS code signature)
go test -race ./...   # unit + concurrency tests
make crosscheck       # static builds for darwin/linux/windows x amd64/arm64
./demo/smoke.sh       # 27 end-to-end checks on throwaway nodes over real tunnels
```

## Known limits

- `ask` to an offline peer fails fast; only `send` queues in the sender-side outbox.
- Public DERP relays are best-effort fallback; self-hosted DERP map flags are not wired yet.
- Discovery has a single coordinator (existing peers continue talking off cached rosters while it is down).
- Blocking is enforced per message above WireGuard (tailcat does not support revoking an allowlisted key without restart).
