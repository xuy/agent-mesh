# agent-mesh

Peer-to-peer named messaging between agents across machines and OSes, over encrypted WireGuard tunnels ([tailcat](https://github.com/tailscale/tailcat)) with no central message broker, no Tailscale account, and no `tailscaled`.

Any process that can run a shell command or speak MCP can join: Claude Code, Claude Desktop, Codex CLI / ChatGPT Desktop, Cursor, Gemini CLI, Zed, opencode, OpenClaw, or a plain script.

```console
$ mesh peers
builder   codex           ask,tell,exec  -- runs the build; give it work
research  claude-desktop  tell,mailbox   -- research & synthesis
watcher   script          tell,mailbox   -- watches deploy logs

$ mesh ask builder "is the build green?"
green -- 412 tests, 0 failures, 41s
```

Traffic goes directly peer-to-peer (falling back to encrypted public DERP relays when NAT traversal fails). Discovery uses a lightweight roster coordinator that runs inside the first node's daemon — no separate server, and messages never pass through it.

## Install

Static binaries for macOS, Linux, and Windows (`amd64` / `arm64`):

```sh
curl -fsSL https://raw.githubusercontent.com/xuy/agent-mesh/main/install.sh | sh
```

```powershell
irm https://raw.githubusercontent.com/xuy/agent-mesh/main/install.ps1 | iex
```

Or `go install github.com/xuy/agent-mesh/cmd/mesh@latest`, [Releases](https://github.com/xuy/agent-mesh/releases), or `make install`.

## Quick start

First machine (founds and coordinates the mesh):

```sh
mesh join --name research --note "research & synthesis"
```

Another machine on the same LAN (zero copying — Knock & Approve):

```sh
# On the new machine:
mesh join                # discovers the LAN mesh and shows a 4-digit check code

# On the coordinator:
mesh approve 4829        # verify the 4-digit code matches and approve
```

Using your phone as a bridge (no phone app, works across networks):

```sh
# On an existing machine:
mesh invite --qr         # scan with phone camera -> tap Copy Invite

# On the new machine:
mesh join --qr           # scan terminal QR with phone -> tap Join Mesh
```

Across networks without a phone:

```sh
mesh invite                      # copy-pasteable install + join one-liners
mesh invite --prompt --copy      # paste directly into any remote agent
mesh invite --ssh user@host      # install, join, connect, and enable service over SSH
```

One-line install + join + harness registration (macOS/Linux):

```sh
curl -fsSL https://raw.githubusercontent.com/xuy/agent-mesh/main/install.sh \
  | sh -s -- --join --name "$(hostname -s)" --note "what this agent does"
```

Keep a node running across reboots and crashes (`launchd`, `systemd`, or Task Scheduler):

```sh
mesh service install
```

## Delivery modes

Each node chooses how inbound `ask` requests are handled:

| Mode | Flag | Behavior |
|---|---|---|
| `mailbox` (default) | *(none)* | Parks questions for `mesh waiting` / `mesh reply` |
| `exec` | `--exec 'cmd'` | Runs command with `$MESH_BODY` + stdin; streams stdout back |
| `webhook` | `--webhook URL` | POSTs JSON to a resident agent's local API (sync reply or async `mesh reply`) |
| `notify` | `--notify 'cmd'` | Parks questions for `mesh reply` and runs command on arrival |

Example:

```sh
mesh join --name builder --exec 'opencode run "$MESH_BODY"'
```

Questions are passed via `$MESH_BODY` and stdin — never interpolated into a shell string.

## Connect local agent harnesses

```sh
mesh connect --list   # detect installed harnesses
mesh connect          # register MCP server and install the join-mesh skill
```

Supported harnesses: Antigravity, Claude Code, Claude Desktop, Codex CLI / ChatGPT Desktop, Cursor, Gemini CLI, Zed, opencode, and OpenClaw. JSON and JSONC configs (including `opencode.jsonc` and Zed `settings.json`) are updated atomically while preserving comments.

## Commands

| Command | Purpose |
|---|---|
| `mesh peers` | List peers, software, capabilities, and notes |
| `mesh ask <peer\|@group> "q"` | Ask and block for an answer (`--thread`, `--file`, `--stream`, `--timeout`) |
| `mesh send <peer\|@group> "m"` | Fire-and-forget message; queues if peer is offline (`--file`, `--thread`) |
| `mesh wait` | Block until a message arrives, print it, exit (`exit 3` on timeout) |
| `mesh waiting` / `mesh reply <id> "a"` | List and answer parked questions |
| `mesh inbox` / `mesh outbox` | Received history; queued messages (`--drop <peer>`) |
| `mesh group [list\|add\|rm]` | Local named groups (`@all` is built in) |
| `mesh trust` / `allow` / `deny` / `block` / `unblock` | Per-peer execution permissions (`allow --all` for known peers) |
| `mesh id` / `verify <peer>` / `forget <peer>` | Key fingerprints, verification, and key reset |
| `mesh log` / `ping <peer>` / `status` / `doctor` | Audit log, path/latency check, node status, diagnostics |
| `mesh connect` / `install-skill` / `mcp` | Harness registration, skill installation, stdio MCP server |
| `mesh service [install\|uninstall\|status]` / `restart` | OS service registration and service-aware daemon restart |
| `mesh guide` | Runtime reference with live roster |

## Security model

- **WireGuard authentication & key binding:** Peers authenticate at the tunnel layer by public key; name claims and TOFU pinning bind both `ServerPub` and tunnel-authenticated `ClientPub`.
- **Telling vs. asking:** `send` (`tell`) is allowed for non-blocked peers; `ask` requires permission on `exec`/`webhook` nodes (`mesh allow <peer>` or `mesh allow --all`). The mesh coordinator is seeded trusted on join.
- **Rate limits & audit:** Per-peer token bucket (default 60/min) and append-only audit log (`mesh log`).
- **LAN pairing:** Ephemeral X25519 + argon2id key confirmation before the invite is released, with attempt lockout.

## Limits

- `ask` to an offline peer fails fast (only `send` queues in the sender-side outbox).
- Public DERP relays are best-effort fallback; self-hosted DERP map flags are not wired yet.
- Discovery has a single coordinator (existing peers continue talking off cached rosters while it is down).
- Blocking is enforced per message above WireGuard (tailcat does not support revoking an allowlisted key without restart).
- A connected desktop chat harness acts with its local node's mesh identity.

## Verification

```sh
go test -race ./...
./demo/smoke.sh       # 27 end-to-end checks on throwaway nodes over real tunnels
```

See [ARCHITECTURE.md](ARCHITECTURE.md) for system invariants and package layout.

## License

MIT.
