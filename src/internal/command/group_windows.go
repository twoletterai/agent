package command

import (
	"os/exec"

	"golang.org/x/sys/windows"
)

// runGroup runs cmd. Stopping it also stops the programs it started: they
// are all in one job object, Windows' form of a process group.
func runGroup(cmd *exec.Cmd) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	// Closing it leaves programs still running in the background alone.
	defer windows.CloseHandle(job)

	cmd.Cancel = func() error {
		windows.TerminateJobObject(job, 1)
		return cmd.Process.Kill() // in case it was not in the job yet
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := addToJob(job, cmd.Process.Pid); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return err
	}
	return cmd.Wait()
}

func addToJob(job windows.Handle, pid int) error {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	return windows.AssignProcessToJobObject(job, process)
}
