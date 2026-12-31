package tools

import (
	"context"
	"time"

	"github.com/twoletterai/agent/src/internal/command"
)

const (
	defaultCommandTimeout = 2 * time.Minute
	maxCommandSeconds     = 3600
)

// CommandTool returns the run_command tool.
func CommandTool(runner *command.Runner) Tool {
	run := func(ctx context.Context, in runCommandInput) (string, error) {
		timeout := defaultCommandTimeout
		if in.TimeoutSeconds > 0 {
			timeout = time.Duration(min(in.TimeoutSeconds, maxCommandSeconds)) * time.Second
		}
		return runner.Run(ctx, in.Command, in.Dir, timeout)
	}
	return newTool("run_command",
		"Run a shell command (bash) on this machine and return its output and exit code. "+
			"Each call is a new shell, with no terminal: cd and variables do not carry over, and nothing can ask for input. "+
			"To leave a program running, start it with nohup, send its output to a file and end with &. "+
			"To read or change files, prefer the file tools where they reach.",
		Schema{
			Properties: map[string]any{
				"command":         stringField("The command line"),
				"dir":             stringField("Absolute path of the folder to run it in (default: " + runner.Dir + ")"),
				"timeout_seconds": integerField("Stop it after this long (default 120, at most 3600)"),
			},
			Required: []string{"command"},
		},
		run)
}

type runCommandInput struct {
	Command        string `json:"command"`
	Dir            string `json:"dir"`
	TimeoutSeconds int64  `json:"timeout_seconds"`
}
