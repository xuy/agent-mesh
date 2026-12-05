# agent-mesh reference

## Discovery & status

```sh
mesh peers [--json]          # peers, software, capabilities, notes
mesh status [--json]         # local node state, relay, hub status
mesh ping <peer>             # latency and direct vs relayed path
mesh doctor                  # diagnostics with fix commands
```

## Messaging

```sh
mesh ask <peer|@group> "question" [--thread ID] [--timeout 10m] [--file PATH] [--stream] [--json]
mesh send <peer|@group> "message" [--thread ID] [--file PATH]
mesh group [list|add <group> <peer...>|rm <group> [peer...]]   # @all is built in
```

- `ask` blocks and prints the answer on stdout (use `--stream` for progress on stderr); fails fast if peer is offline.
- `send` queues in the local outbox if the peer is offline and drains automatically on reconnect (`mesh outbox`, `mesh outbox --drop <peer> [--id ID]`).
- `--file` attaches checksummed files; `mesh wait` prints where received files were saved.

## Receiving & answering

```sh
mesh waiting [--json]        # questions parked for you
mesh reply <id> "answer"     # answer one
mesh inbox [--all] [-n 20]   # message history
mesh wait --timeout 30m [--since ID]   # block until message arrives (exit 3 on timeout)
```

Messages always land in `inbox` / `waiting`. Run `mesh wait` in the background if your harness preserves background tasks across turns; otherwise use `mesh join --notify '<cmd>'`.

## Trust & setup

```sh
mesh trust [--json]          # pinned keys and ask permissions
mesh allow <peer|--all>      # allow peer(s) to ask this node to do work
mesh deny / block / unblock / verify / forget <peer>
mesh log [-n 30]             # audit log (accepted and refused)
mesh id                      # local key fingerprint
mesh invite [--qr|--lan|--prompt|--copy|--ssh user@host]  # add another machine
mesh approve [code]          # approve a LAN machine knocking via `mesh join`
mesh connect [--list]        # register MCP server & skill with local harnesses
mesh service [install|uninstall|status]
mesh restart                 # service-aware daemon restart
```
