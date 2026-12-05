package connect

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xuy/agent-mesh/internal/config"
)

// claudeCode registers with Claude Code through its own CLI where that exists.
//
// Its user config holds session state as well as settings, so this does not
// edit it: `claude mcp add` is the supported path and knows the file's shape
// better than we do.
func claudeCode() Target {
	return Target{
		Name: "claude-code", Label: "Claude Code",
		Present: func() bool {
			_, err := exec.LookPath("claude")
			return err == nil || exists(filepath.Join(home(), ".claude"))
		},
		Connect: func(exe, node string) Result {
			r := Result{Name: "claude-code", Label: "Claude Code", Present: true}
			manual := fmt.Sprintf("claude mcp add --scope user agent-mesh -- %s mcp --name %s",
				strconv.Quote(exe), strconv.Quote(node))
			if _, err := exec.LookPath("claude"); err != nil {
				r.Detail = "the `claude` command is not on PATH"
				r.Manual = manual
				return r
			}
			// Replace any previous registration rather than failing on it.
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = exec.CommandContext(rmCtx, "claude", "mcp", "remove", "--scope", "user", "agent-mesh").Run()
			rmCancel()

			addCtx, addCancel := context.WithTimeout(context.Background(), 15*time.Second)
			out, err := exec.CommandContext(addCtx, "claude", "mcp", "add", "--scope", "user",
				"agent-mesh", "--", exe, "mcp", "--name", node).CombinedOutput()
			addCancel()
			if err != nil {
				r.Detail = strings.TrimSpace(string(out))
				r.Manual = manual
				return r
			}
			r.Done = true
			r.Detail = "registered with `claude mcp add`"
			return r
		},
	}
}

func hasTOMLSection(content, header string) bool {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if idx := strings.IndexByte(trimmed, '#'); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		if trimmed == header {
			return true
		}
	}
	return false
}

// codexTarget registers with the Codex CLI and the ChatGPT desktop app, which
// share a harness and a config file.
//
// The config is TOML, so this appends a table rather than reparsing and
// rewriting the file: appending is the one edit that cannot reorder or drop
// somebody else's settings.
func codexTarget() Target {
	path := func() string { return filepath.Join(home(), ".codex", "config.toml") }
	return Target{
		Name: "codex", Label: "Codex CLI / ChatGPT desktop",
		Present: func() bool { return exists(filepath.Dir(path())) || hasBin("codex") },
		Connect: func(exe, node string) Result {
			r := Result{Name: "codex", Label: "Codex CLI / ChatGPT desktop", Present: true}
			block := fmt.Sprintf("\n[mcp_servers.agent-mesh]\ncommand = %q\nargs = [\"mcp\", \"--name\", %q]\n",
				exe, node)
			p := path()
			mode := os.FileMode(0o600)
			var existing []byte
			if st, err := os.Stat(p); err == nil {
				mode = st.Mode().Perm()
				b, rerr := os.ReadFile(p)
				if rerr != nil {
					r.Detail = rerr.Error()
					r.Manual = block
					return r
				}
				existing = b
			} else if !os.IsNotExist(err) {
				r.Detail = err.Error()
				r.Manual = block
				return r
			}
			if hasTOMLSection(string(existing), "[mcp_servers.agent-mesh]") {
				r.Done = true
				r.Detail = "already registered in " + p
				return r
			}
			backupOnce(p, existing)
			updated := append(append([]byte(nil), existing...), []byte(block)...)
			if err := config.WriteAtomic(p, updated, mode); err != nil {
				r.Detail = err.Error()
				r.Manual = block
				return r
			}
			r.Done = true
			r.Detail = "registered in " + p
			return r
		},
	}
}

func opencodeEntry(exe, node string) map[string]any {
	return map[string]any{
		"type":    "local",
		"command": []any{exe, "mcp", "--name", node},
	}
}

// opencodeTarget wires opencode: plain opencode.json is updated safely when
// present; opencode.jsonc is never rewritten because it may contain comments.
func opencodeTarget() Target {
	dir := func() string { return xdgConfigDir("opencode") }
	return Target{
		Name: "opencode", Label: "opencode",
		Present: func() bool { return exists(dir()) || hasBin("opencode") },
		Connect: func(exe, node string) Result {
			r := Result{Name: "opencode", Label: "opencode", Present: true}
			jsonc := filepath.Join(dir(), "opencode.jsonc")
			plain := filepath.Join(dir(), "opencode.json")
			if exists(jsonc) {
				r.Done = true
				r.Detail = "opencode.jsonc left untouched to preserve comments (MCP snippet printed below)"
				r.Manual = fmt.Sprintf(`  "mcp": {
    "agent-mesh": { "type": "local", "command": [%q, "mcp", "--name", %q] }
  }

  (add to %s by hand -- it may contain comments, and rewriting it as plain
   JSON would delete them)`, exe, node, jsonc)
				return r
			}
			if exists(plain) {
				changed, where, err := mergeJSONServer(plain, "mcp", exe, node, opencodeEntry)
				if err != nil {
					r.Detail = err.Error()
					r.Manual = snippetFor("mcp", exe, node, opencodeEntry)
					return r
				}
				r.Done = true
				if changed {
					r.Detail = "registered in " + where
				} else {
					r.Detail = "already registered in " + where
				}
				return r
			}
			r.Done = true
			r.Detail = "uses the join-mesh skill (or add the MCP block below to opencode.jsonc)"
			r.Manual = snippetFor("mcp", exe, node, opencodeEntry)
			return r
		},
	}
}

// openclawTarget covers resident agents that are always running and have a
// local API, of which OpenClaw is the one most people have.
func openclawTarget() Target {
	dirs := func() []string {
		return []string{
			filepath.Join(home(), ".openclaw"),
			xdgConfigDir("openclaw"),
		}
	}
	return Target{
		Name: "openclaw", Label: "OpenClaw (or another resident agent)",
		Present: func() bool {
			for _, d := range dirs() {
				if exists(d) {
					return true
				}
			}
			return hasBin("openclaw")
		},
		Connect: func(exe, node string) Result {
			return Result{
				Name: "openclaw", Label: "OpenClaw (or another resident agent)", Present: true,
				Detail: "a resident agent is a peer, not a tool-server client",
				Manual: fmt.Sprintf(`run it as its own node, delivering into its live session:

    mesh join --name %s --agent openclaw \
      --webhook "http://127.0.0.1:8080/api/sessions/main/messages" \
      --webhook-header "Authorization: Bearer $YOUR_TOKEN"

  (the port and token are from the agent's own gateway config. If it only
   acknowledges a message rather than answering it, that is fine -- the answer
   comes back later with 'mesh reply'.)`, node),
			}
		},
	}
}

func hasBin(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}
