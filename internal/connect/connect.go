// Package connect registers the mesh with the agent harnesses installed on
// this machine.
//
// This is where the promise of "any agent" is either kept or not. Every
// harness here is one someone actually runs, and each gets the best
// integration it can accept rather than the same one everywhere -- a skill
// where skills exist, a tool server where that is all there is.
//
// The rule throughout: never damage a config we do not fully understand. A
// file we can parse is updated atomically with a backup beside it; a file we
// cannot is left alone and the exact snippet is printed instead.
package connect

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xuy/agent-mesh/internal/config"
)

// Result is what happened for one harness.
type Result struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Present bool   `json:"present"`
	Done    bool   `json:"done"`
	Detail  string `json:"detail"`
	// Manual is a snippet for the person to paste, when we would not edit the
	// file safely ourselves.
	Manual string `json:"manual,omitempty"`
}

// Target is one harness we know how to register with.
type Target struct {
	Name  string
	Label string
	// Present reports whether this harness looks installed.
	Present func() bool
	// Connect registers the mesh. exe is the absolute path to this binary and
	// node is the mesh node the harness should act as.
	Connect func(exe, node string) Result
}

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

func xdgConfigDir(sub string) string {
	if runtime.GOOS == "windows" {
		if d := os.Getenv("APPDATA"); d != "" {
			return filepath.Join(d, sub)
		}
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, sub)
	}
	return filepath.Join(home(), ".config", sub)
}

func exists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

// serverEntry is the tool-server definition nearly every harness shares.
func serverEntry(exe, node string) map[string]any {
	return map[string]any{
		"command": exe,
		"args":    []any{"mcp", "--name", node},
	}
}

// zedEntry adds the field Zed requires and the others do not. Without
// "source", Zed ignores the entry.
func zedEntry(exe, node string) map[string]any {
	e := serverEntry(exe, node)
	e["source"] = "custom"
	return e
}

// Snippet renders the generic MCP config a person would paste by hand.
func Snippet(exe, node string) string {
	return snippetFor("mcpServers", exe, node, serverEntry)
}

func snippetFor(section, exe, node string, entry func(string, string) map[string]any) string {
	if entry == nil {
		entry = serverEntry
	}
	b, _ := json.MarshalIndent(map[string]any{
		section: map[string]any{"agent-mesh": entry(exe, node)},
	}, "", "  ")
	return string(b)
}

// backupOnce saves the original file before the first mesh edit without
// overwriting an existing pre-mesh backup on subsequent re-runs.
func backupOnce(path string, original []byte) {
	bak := path + ".mesh-backup"
	if exists(bak) || len(original) == 0 {
		return
	}
	_ = os.WriteFile(bak, original, 0o600)
}

// mergeJSONServer adds the mesh to a JSON config under the given key path,
// leaving everything else in the file untouched.
//
// It refuses rather than guesses: a file that does not parse is not rewritten.
func mergeJSONServer(path string, section string, exe, node string, entry func(string, string) map[string]any) (bool, string, error) {
	cfg := map[string]any{}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return false, "", rerr
		}
		if len(strings.TrimSpace(string(b))) > 0 {
			if err := json.Unmarshal(b, &cfg); err != nil {
				return false, "", fmt.Errorf("%s is not plain JSON this can edit safely", filepath.Base(path))
			}
		}
		backupOnce(path, b)
	} else if !os.IsNotExist(err) {
		return false, "", err
	}

	var servers map[string]any
	if raw, ok := cfg[section]; ok && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return false, "", fmt.Errorf("%s has a non-object %q field; refusing to overwrite", filepath.Base(path), section)
		}
		servers = m
	} else {
		servers = map[string]any{}
	}
	before, _ := json.Marshal(servers["agent-mesh"])
	servers["agent-mesh"] = entry(exe, node)
	after, _ := json.Marshal(servers["agent-mesh"])
	cfg[section] = servers

	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return false, "", err
	}
	if err := config.WriteAtomic(path, append(out, '\n'), mode); err != nil {
		return false, "", err
	}
	changed := string(before) != string(after)
	return changed, path, nil
}

func jsonTarget(name, label, section string, paths func() string, entry func(string, string) map[string]any) Target {
	if entry == nil {
		entry = serverEntry
	}
	return Target{
		Name: name, Label: label,
		Present: func() bool {
			p := paths()
			return exists(p) || exists(filepath.Dir(p))
		},
		Connect: func(exe, node string) Result {
			p := paths()
			changed, where, err := mergeJSONServer(p, section, exe, node, entry)
			if err != nil {
				return Result{Name: name, Label: label, Present: true,
					Detail: err.Error(), Manual: snippetFor(section, exe, node, entry)}
			}
			detail := "already registered in " + where
			if changed {
				detail = "registered in " + where
			}
			return Result{Name: name, Label: label, Present: true, Done: true, Detail: detail}
		},
	}
}

// Targets are the harnesses this machine might have.
func Targets() []Target {
	return []Target{
		claudeCode(),
		jsonTarget("claude-desktop", "Claude Desktop", "mcpServers", claudeDesktopConfig, nil),
		codexTarget(),
		jsonTarget("cursor", "Cursor", "mcpServers", func() string {
			return filepath.Join(home(), ".cursor", "mcp.json")
		}, nil),
		jsonTarget("gemini-cli", "Gemini CLI", "mcpServers", func() string {
			return filepath.Join(home(), ".gemini", "settings.json")
		}, nil),
		jsonTarget("zed", "Zed", "context_servers", zedConfig, zedEntry),
		opencodeTarget(),
		openclawTarget(),
	}
}

func zedConfig() string {
	if runtime.GOOS == "windows" {
		if d := os.Getenv("APPDATA"); d != "" {
			return filepath.Join(d, "Zed", "settings.json")
		}
	}
	return filepath.Join(xdgConfigDir("zed"), "settings.json")
}

func claudeDesktopConfig() string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home(), "Library", "Application Support", "Claude", "claude_desktop_config.json")
	case "windows":
		if d := os.Getenv("APPDATA"); d != "" {
			return filepath.Join(d, "Claude", "claude_desktop_config.json")
		}
	}
	return filepath.Join(xdgConfigDir("Claude"), "claude_desktop_config.json")
}
