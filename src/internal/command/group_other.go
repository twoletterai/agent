//go:build !unix

package command

import "os/exec"

// killWholeGroup does nothing here: stopping cmd stops only the shell.
func killWholeGroup(cmd *exec.Cmd) {}
