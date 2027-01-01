package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// This uses the ssh program rather than a library, so the person's own keys,
// agent, known hosts and ~/.ssh/config all apply.

// readTokenOverSSH reads the token file on host. file "" means the default one
// of the agent called name.
func readTokenOverSSH(ctx context.Context, host, name, file string) (string, error) {
	script := `cat -- "${XDG_CONFIG_HOME:-$HOME/.config}/agent/tokens/$1"`
	arg := name
	if file != "" {
		script, arg = `cat -- "$1"`, file
	}
	// sh, because the login shell there may be one with another syntax.
	remote := "sh -c " + shellQuote(script) + " sh " + shellQuote(arg)
	cmd := exec.CommandContext(ctx, "ssh", "-T", "--", host, remote)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read the agent's token on %s: %w", host, withStderr(err, stderr.String()))
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", fmt.Errorf("the agent's token file on %s is empty", host)
	}
	return token, nil
}

// shellQuote makes s one word for a shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func withStderr(err error, stderr string) error {
	if stderr = strings.TrimSpace(clean(stderr)); stderr != "" {
		return errors.New(stderr)
	}
	return err
}

// sshConn is a connection to an address on another computer, carried by the
// standard input and output of an ssh process.
type sshConn struct {
	io.ReadCloser  // ssh's output
	io.WriteCloser // ssh's input
	cmd            *exec.Cmd
	stderr         bytes.Buffer // complete once exited is closed
	exited         chan struct{}
	once           sync.Once
}

// dialSSH connects to addr (host:port) as seen from host. Unless mayAsk, ssh
// fails rather than ask for a password.
func dialSSH(host, addr string, mayAsk bool) (*sshConn, error) {
	args := []string{"-T", "-o", "ConnectTimeout=15"}
	if !mayAsk {
		args = append(args, "-o", "BatchMode=yes")
	}
	c := &sshConn{cmd: exec.Command("ssh", append(args, "-W", addr, "--", host)...), exited: make(chan struct{})}
	c.cmd.Stderr = &c.stderr
	in, err := c.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Not StdoutPipe: Wait closes that one, perhaps before the last read.
	out, outWriter := io.Pipe()
	c.cmd.Stdout = outWriter
	c.WriteCloser, c.ReadCloser = in, out
	if err := c.cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		c.cmd.Wait()
		close(c.exited)
		outWriter.Close()
	}()
	return c, nil
}

// failure is what ssh said if it has already given up, or else err.
func (c *sshConn) failure(err error) error {
	select {
	case <-c.exited:
		return withStderr(err, c.stderr.String())
	case <-time.After(200 * time.Millisecond):
		return err
	}
}

func (c *sshConn) Close() error {
	c.once.Do(func() {
		c.cmd.Process.Kill()
		c.WriteCloser.Close()
		c.ReadCloser.Close()
	})
	return nil
}

// The rest of net.Conn. Deadlines are not needed: closing unblocks everything.
func (c *sshConn) LocalAddr() net.Addr              { return sshAddr{} }
func (c *sshConn) RemoteAddr() net.Addr             { return sshAddr{} }
func (c *sshConn) SetDeadline(time.Time) error      { return nil }
func (c *sshConn) SetReadDeadline(time.Time) error  { return nil }
func (c *sshConn) SetWriteDeadline(time.Time) error { return nil }

type sshAddr struct{}

func (sshAddr) Network() string { return "ssh" }
func (sshAddr) String() string  { return "ssh" }
