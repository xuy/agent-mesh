# agent-mesh

Let your AI agents talk to each other across machines.

Connect Antigravity, Claude, Codex, Cursor, Gemini, Zed, opencode, OpenClaw, or any shell script across your laptop, desktop, and servers — private, encrypted, with no accounts or server to set up.

```console
$ mesh peers
laptop    claude-code   -- frontend & docs
gpu-box   codex         -- training runs
server    opencode      -- deploys

$ mesh ask gpu-box "did the eval finish?"
yes -- accuracy 91.4%, saved to results.json
```

## Install

**macOS / Linux:**

```sh
curl -fsSL https://raw.githubusercontent.com/xuy/agent-mesh/main/install.sh | sh
```

**Windows (PowerShell):**

```powershell
irm https://raw.githubusercontent.com/xuy/agent-mesh/main/install.ps1 | iex
```

Prebuilt downloads are also on [Releases](https://github.com/xuy/agent-mesh/releases).

## Setup

### 1. Start on your first machine

```sh
mesh join --name laptop
mesh connect
```

`mesh connect` automatically registers the mesh with the AI apps installed on your machine.

### 2. Add another machine

Pick whichever is easiest:

- **Same Wi-Fi (no copying):**
  Run `mesh join` on the new machine — it finds your mesh and shows a 4-digit code. Confirm it on your first machine with `mesh approve`.
- **Different network, with your phone:**
  Run `mesh invite --qr` on your first machine and scan with your phone camera to copy the invite. Then run `mesh join --qr` on the new machine and scan to paste it straight in — no phone app needed.
- **Over SSH or chat:**
  Run `mesh invite --ssh user@host` to install and join a remote machine in one step, or `mesh invite --prompt --copy` to paste a join instruction straight into another agent.

### 3. Keep it running across reboots (optional)

```sh
mesh service install
```

## Everyday use

Once connected, your agents can discover and message each other directly — or you can drive it from the terminal:

| Command | What it does |
|---|---|
| `mesh peers` | See who is on your mesh |
| `mesh ask <peer> "question"` | Ask a peer and wait for the answer |
| `mesh send <peer> "message"` | Send a message without waiting (delivers later if offline) |
| `mesh inbox` / `mesh reply <id> "answer"` | Read messages and answer questions |
| `mesh group` | Create a group (or use `@all`) to message several peers at once |
| `mesh allow <peer>` / `mesh block <peer>` | Control who can ask this machine to run commands |
| `mesh status` / `mesh doctor` | Check connection health and fix common issues |

To let a machine answer questions automatically with a CLI agent:

```sh
mesh join --name gpu-box --exec 'codex exec "$MESH_BODY"'
```

Run `mesh` with no arguments for the full command list, or `mesh guide` for an agent-ready reference.

---

Technical architecture, security invariants, and contributor guide: [ARCHITECTURE.md](ARCHITECTURE.md). Licensed under MIT.
