package command

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// maxOutput is how much of a command's output the model gets: half from
// the start and half from the end.
const maxOutput = 64 * 1024

// Runner runs commands in a shell, as the user the agent runs as.
type Runner struct {
	Rules *Rules
	// Dir is where commands start unless they say otherwise.
	Dir string
	// HideEnv names environment variables commands do not get, such as the
	// agent's own secrets.
	HideEnv []string
}

// Run runs line and returns its output, stdout and stderr together, with a
// last line saying how it ended. The error is only for a command that was
// refused or could not start.
func (r *Runner) Run(ctx context.Context, line, dir string, timeout time.Duration) (string, error) {
	if err := r.Rules.Check(line); err != nil {
		return "", err
	}
	shell, args, err := findShell()
	if err != nil {
		return "", err
	}
	if dir == "" {
		dir = r.Dir
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, append(args, line)...)
	cmd.Dir = dir
	cmd.Env = r.environment()
	output := &limitedBuffer{}
	cmd.Stdout, cmd.Stderr = output, output
	killWholeGroup(cmd)
	// A program left running in the background may hold the output open.
	cmd.WaitDelay = time.Second

	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return output.String() + fmt.Sprintf("\n[stopped: still running after %s]", timeout), nil
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		return output.String() + "\n[exit code 0]", nil
	case errors.As(err, &exit):
		return output.String() + fmt.Sprintf("\n[%s]", strings.Replace(exit.Error(), "exit status", "exit code", 1)), nil
	default:
		return "", err
	}
}

// findShell prefers bash, which is what Rules parses. Startup files are
// skipped, so aliases cannot change what a command means.
func findShell() (path string, args []string, err error) {
	if path, err := exec.LookPath("bash"); err == nil {
		return path, []string{"--noprofile", "--norc", "-c"}, nil
	}
	if path, err := exec.LookPath("sh"); err == nil {
		return path, []string{"-c"}, nil
	}
	return "", nil, errors.New("no shell found: commands need bash or sh")
}

func (r *Runner) environment() []string {
	hidden := map[string]bool{"BASH_ENV": true, "ENV": true} // startup files, too
	for _, name := range r.HideEnv {
		hidden[name] = true
	}
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !hidden[name] {
			env = append(env, entry)
		}
	}
	return env
}

// limitedBuffer keeps the first and last maxOutput/2 bytes written to it.
type limitedBuffer struct {
	mu      sync.Mutex
	head    []byte
	tail    []byte
	dropped int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	const half = maxOutput / 2
	rest := p
	if room := half - len(b.head); room > 0 {
		n := min(room, len(rest))
		b.head = append(b.head, rest[:n]...)
		rest = rest[n:]
	}
	b.tail = append(b.tail, rest...)
	if extra := len(b.tail) - half; extra > 0 {
		b.dropped += extra
		b.tail = append(b.tail[:0], b.tail[extra:]...)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := string(b.head)
	if b.dropped > 0 {
		text += fmt.Sprintf("\n[... %d bytes left out ...]\n", b.dropped)
	}
	return strings.TrimRight(strings.ToValidUTF8(text+string(b.tail), "?"), "\n")
}
