//go:build unix

package command

import (
	"os/exec"
	"syscall"
)

// runGroup runs cmd. Stopping it also stops the programs it started.
func runGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return cmd.Run()
}
