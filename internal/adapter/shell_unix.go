//go:build !windows

package adapter

import (
	"os/exec"
	"syscall"
	"time"
)

// shellArgv returns the argv that runs cmd through the platform's shell.
// An adapter command reads the question from "$MESH_BODY" or stdin.
func shellArgv(shell, cmd string) []string {
	if shell == "" {
		shell = "sh"
	}
	return []string{shell, "-c", cmd}
}

// configureCmd places the subprocess in its own process group so cancelling
// the context kills grandchildren too rather than hanging on inherited pipes.
func configureCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
}

// ShellHint describes how an adapter command refers to the question on this
// platform, for error messages and docs.
const ShellHint = `sh -c, so refer to the question as "$MESH_BODY"`
