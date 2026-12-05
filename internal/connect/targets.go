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

// antigravityTarget registers with Antigravity (CLI / IDE) via its shared
// mcp_config.json under ~/.gemini/config/mcp_config.json.
func antigravityTarget() Target {
	cfgPath := func() string {
		return filepath.Join(home(), ".gemini", "config", "mcp_config.json")
	}
	return Target{
		Name: "antigravity", Label: "Antigravity",
		Present: func() bool {
			return hasBin("agy") ||
				exists(filepath.Join(home(), ".gemini", "antigravity-cli")) ||
				exists(filepath.Join(home(), ".gemini", "antigravity")) ||
				exists(cfgPath())
		},
		Connect: func(exe, node string) Result {
			p := cfgPath()
			changed, where, err := mergeJSONServer(p, "mcpServers", exe, node, serverEntry)
			if err != nil {
				return Result{Name: "antigravity", Label: "Antigravity", Present: true,
					Detail: err.Error(), Manual: Snippet(exe, node)}
			}
			detail := "already registered in " + where
			if changed {
				detail = "registered in " + where
			}
			return Result{Name: "antigravity", Label: "Antigravity", Present: true, Done: true, Detail: detail}
		},
	}
}

// claudeCode registers via `claude mcp add` so Claude Code manages its own
// stateful user config file.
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

// codexTarget appends a TOML table for Codex CLI and ChatGPT Desktop.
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

// opencodeTarget updates opencode.jsonc (preserving comments via HuJSON) or
// opencode.json.
func opencodeTarget() Target {
	dir := func() string { return xdgConfigDir("opencode") }
	return Target{
		Name: "opencode", Label: "opencode",
		Present: func() bool { return exists(dir()) || hasBin("opencode") },
		Connect: func(exe, node string) Result {
			p := filepath.Join(dir(), "opencode.jsonc")
			if !exists(p) {
				plain := filepath.Join(dir(), "opencode.json")
				if exists(plain) {
					p = plain
				}
			}
			changed, where, err := mergeJSONServer(p, "mcp", exe, node, opencodeEntry)
			if err != nil {
				return Result{Name: "opencode", Label: "opencode", Present: true,
					Detail: err.Error(), Manual: snippetFor("mcp", exe, node, opencodeEntry)}
			}
			detail := "already registered in " + where
			if changed {
				detail = "registered in " + where
			}
			return Result{Name: "opencode", Label: "opencode", Present: true, Done: true, Detail: detail}
		},
	}
}

// openclawTarget covers resident agents with a local HTTP API.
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
				Detail: "a resident agent joins as its own webhook node (command below)",
				Manual: `run it as its own node, delivering into its live session:

    mesh join --name openclaw --agent openclaw \
      --webhook "http://127.0.0.1:8080/api/sessions/main/messages" \
      --webhook-header "Authorization: Bearer $YOUR_TOKEN"

  (port and token come from your agent's gateway config)`,
			}
		},
	}
}

func hasBin(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}
