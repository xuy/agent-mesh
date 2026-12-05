//go:build windows

package config

import (
	"os"
	"path/filepath"
)

func defaultHome() string {
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return filepath.Join(d, "agent-mesh")
	}
	d, err := os.UserHomeDir()
	if err != nil {
		return "agent-mesh"
	}
	return filepath.Join(d, "AppData", "Local", "agent-mesh")
}

// socketDir keeps the control socket under Home() when short enough (so
// MESH_HOME isolates tests and parallel instances), falling back to a short
// temp subdirectory when Home() would exceed Windows's 108-byte AF_UNIX
// sun_path limit.
func socketDir() string {
	h := Home()
	// Leave room for "\mesh-xxxxxxxx-<name>.sock" (~40-80 bytes).
	if len(h) <= 45 {
		return h
	}
	return filepath.Join(os.TempDir(), "agent-mesh")
}

// EnsureSocketDir creates socketDir if needed.
func EnsureSocketDir() (string, error) {
	dir := socketDir()
	return dir, os.MkdirAll(dir, 0o700)
}
