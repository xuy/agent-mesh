package service

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/xuy/agent-mesh/internal/config"
)

type systemd struct{}

func newManager() Manager { return systemd{} }

func (systemd) Describe() string { return "systemd (a user unit)" }

func unitPath(name string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "systemd", "user", label(name)+".service")
}

// quoteSystemd escapes a value for systemd unit files: double % specifiers,
// escape backslashes and double quotes, and strip newlines.
func quoteSystemd(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, `%`, `%%`)
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func (s systemd) Install(name, exe string) error {
	if err := config.ValidateNodeName(name); err != nil {
		return err
	}
	var envLines strings.Builder
	fmt.Fprintf(&envLines, "Environment=%s\n", quoteSystemd("MESH_HOME="+config.Home()))
	if pathEnv := os.Getenv("PATH"); pathEnv != "" {
		fmt.Fprintf(&envLines, "Environment=%s\n", quoteSystemd("PATH="+pathEnv))
	}
	unit := fmt.Sprintf(`[Unit]
Description=agent-mesh node %s
After=network-online.target

[Service]
Type=simple
%sExecStart=%s up --name %s --foreground
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
`, strings.ReplaceAll(name, "%", "%%"), envLines.String(), quoteSystemd(exe), quoteSystemd(name))

	p := unitPath(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(unit), 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "--user", "enable", "--now", label(name)+".service").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// Without lingering, a user unit stops when the last session ends. Warn
	// rather than failing the install, because the service is already active.
	if err := exec.Command("loginctl", "enable-linger").Run(); err != nil {
		who := os.Getenv("USER")
		if who == "" {
			if u, uerr := user.Current(); uerr == nil {
				who = u.Username
			}
		}
		fmt.Fprintf(os.Stderr, "note: service installed, but lingering is off so it will stop on logout. Enable it with:\n    sudo loginctl enable-linger %s\n", who)
	}
	return nil
}

func (s systemd) Uninstall(name string) error {
	if err := config.ValidateNodeName(name); err != nil {
		return err
	}
	_ = exec.Command("systemctl", "--user", "disable", "--now", label(name)+".service").Run()
	if err := os.Remove(unitPath(name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	return nil
}

func (s systemd) Restart(name string) error {
	if err := config.ValidateNodeName(name); err != nil {
		return err
	}
	if out, err := exec.Command("systemctl", "--user", "restart", label(name)+".service").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl restart: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s systemd) Status(name string) (string, error) {
	if err := config.ValidateNodeName(name); err != nil {
		return "", err
	}
	if _, err := os.Stat(unitPath(name)); os.IsNotExist(err) {
		return "not installed", nil
	}
	out, _ := exec.Command("systemctl", "--user", "is-active", label(name)+".service").CombinedOutput()
	return "installed, " + strings.TrimSpace(string(out)), nil
}
