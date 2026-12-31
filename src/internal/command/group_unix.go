//go:build unix

package command

import (
	"os/exec"
	"syscall"
)

// killWholeGroup makes stopping cmd also stop the programs it started.
func killWholeGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
