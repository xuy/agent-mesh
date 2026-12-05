// Package connect registers the mesh MCP server with detected local agent harnesses.
// JSON and JSONC (with comments) configs are updated atomically with a one-time
// backup while preserving comments; syntactically invalid files are left untouched
// and a manual snippet is returned.
package connect

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/tailscale/hujson"
	"github.com/xuy/agent-mesh/internal/config"
)

// Result is what happened for one harness.
type Result struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Present bool   `json:"present"`
	Done    bool   `json:"done"`
	Detail  string `json:"detail"`
	Manual  string `json:"manual,omitempty"`
}

// Target is one harness we know how to register with.
type Target struct {
	Name    string
	Label   string
	Present func() bool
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

func serverEntry(exe, node string) map[string]any {
	return map[string]any{
		"command": exe,
		"args":    []any{"mcp", "--name", node},
	}
}

// zedEntry adds the "source" field Zed requires (without it Zed silently ignores the entry).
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

func backupOnce(path string, original []byte) {
	bak := path + ".mesh-backup"
	if exists(bak) || len(original) == 0 {
		return
	}
	_ = os.WriteFile(bak, original, 0o600)
}

func escapePtr(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	return strings.ReplaceAll(s, "/", "~1")
}

// resolveWritePath follows an existing symlink so atomic rename updates the
// symlink target instead of replacing the symlink with a regular file.
func resolveWritePath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// mergeJSONServer adds or updates agent-mesh under section in a JSON or JSONC
// config file, preserving unrelated settings and comments.
func mergeJSONServer(path string, section string, exe, node string, entry func(string, string) map[string]any) (bool, string, error) {
	writePath := resolveWritePath(path)
	want := entry(exe, node)
	wantJSON, err := json.Marshal(want)
	if err != nil {
		return false, "", err
	}

	mode := os.FileMode(0o600)
	var raw []byte
	if st, err := os.Stat(writePath); err == nil {
		mode = st.Mode().Perm()
		b, rerr := os.ReadFile(writePath)
		if rerr != nil {
			return false, "", rerr
		}
		raw = b
	} else if !os.IsNotExist(err) {
		return false, "", err
	}

	// Brand-new or empty file: write clean JSON directly.
	if len(strings.TrimSpace(string(raw))) == 0 {
		out, err := json.MarshalIndent(map[string]any{
			section: map[string]any{"agent-mesh": want},
		}, "", "  ")
		if err != nil {
			return false, "", err
		}
		if err := config.WriteAtomic(writePath, append(out, '\n'), mode); err != nil {
			return false, "", err
		}
		return true, path, nil
	}

	// Existing file: parse as HuJSON (JSON + comments + trailing commas) so
	// comments survive intact, and refuse syntactically invalid files.
	ast, err := hujson.Parse(raw)
	if err != nil {
		return false, "", fmt.Errorf("%s could not be parsed safely: %v", filepath.Base(path), err)
	}
	if _, ok := ast.Value.(*hujson.Object); !ok {
		return false, "", fmt.Errorf("%s root is not a JSON object; refusing to overwrite", filepath.Base(path))
	}

	secPtr := "/" + escapePtr(section)
	entryPtr := secPtr + "/agent-mesh"
	secNode := ast.Find(secPtr)
	if secNode != nil {
		if _, ok := secNode.Value.(*hujson.Object); !ok {
			return false, "", fmt.Errorf("%s has a non-object %q field; refusing to overwrite", filepath.Base(path), section)
		}
		if cur := ast.Find(entryPtr); cur != nil {
			c := cur.Clone()
			c.Standardize()
			var got any
			if json.Unmarshal(c.Pack(), &got) == nil {
				gotJSON, _ := json.Marshal(got)
				if string(gotJSON) == string(wantJSON) {
					return false, path, nil
				}
			}
		}
	}

	var ops []map[string]any
	if secNode == nil {
		ops = []map[string]any{{"op": "add", "path": secPtr, "value": map[string]any{"agent-mesh": want}}}
	} else {
		ops = []map[string]any{{"op": "add", "path": entryPtr, "value": want}}
	}
	patchBytes, err := json.Marshal(ops)
	if err != nil {
		return false, "", err
	}
	if err := ast.Patch(patchBytes); err != nil {
		return false, "", fmt.Errorf("patching %s: %w", filepath.Base(path), err)
	}
	ast.Format()
	out := ast.Pack()
	if len(out) == 0 || out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}

	backupOnce(writePath, raw)
	if err := config.WriteAtomic(writePath, out, mode); err != nil {
		return false, "", err
	}
	return true, path, nil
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

// Targets returns the supported local agent harnesses.
func Targets() []Target {
	return []Target{
		antigravityTarget(),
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
