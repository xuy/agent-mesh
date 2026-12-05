//go:build !windows

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func defaultHome() string {
	d, err := os.UserHomeDir()
	if err != nil {
		return ".agent-mesh"
	}
	return filepath.Join(d, ".agent-mesh")
}

// isPrivateUserDir reports whether dir already exists as a non-symlink
// directory owned by the current user with no group or world permissions
// (e.g. macOS's per-user /var/folders/.../T).
func isPrivateUserDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return false
	}
	return fi.Mode().Perm()&0o077 == 0
}

// socketDir returns a private, short directory for Unix control sockets.
//
// Unix socket paths have a hard ~104-byte limit on macOS (108 on Linux), so
// putting sockets under MESH_HOME breaks when MESH_HOME is deep. We prefer
// XDG_RUNTIME_DIR, then an already-private per-user temp dir (macOS), and
// otherwise a per-UID 0700 subdirectory under os.TempDir() (Linux /tmp) so
// other local users cannot pre-create or hijack sockets.
func socketDir() string {
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		return filepath.Join(xdg, "agent-mesh")
	}
	tmp := filepath.Clean(os.TempDir())
	if isPrivateUserDir(tmp) {
		return tmp
	}
	return filepath.Join(tmp, fmt.Sprintf("agent-mesh-%d", os.Getuid()))
}

// EnsureSocketDir creates socketDir if needed and verifies it is a private
// directory owned by the current user, refusing symlinks or foreign ownership.
func EnsureSocketDir() (string, error) {
	dir := socketDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("socket dir %s is not a real directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("socket dir %s is owned by uid %d, not %d", dir, st.Uid, os.Getuid())
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", err
		}
	}
	return dir, nil
}
