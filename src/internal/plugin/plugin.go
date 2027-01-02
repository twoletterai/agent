// Package plugin runs connection plugins: separate programs, in any
// language, that give clients another way to reach the agent.
//
// A plugin is itself a client of the agent's API (internal/server). It
// listens however it likes, and passes messages on. It has no other
// access: whoever comes in through it still needs the client token.
//
// A plugin is a folder with a plugin.yaml, in the format of a tool
// package (internal/toolpkg). docs/plugins.md describes how to write one.
package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/twoletterai/agent/src/internal/toolpkg"
)

// Environment variables a plugin is started with.
const (
	EnvURL      = "AGENT_URL"       // the agent's WebSocket address
	EnvSettings = "PLUGIN_SETTINGS" // the plugin's settings from agent.yaml, as JSON
)

// Config names a plugin and its settings.
type Config struct {
	Name     string         `yaml:"name"`
	Settings map[string]any `yaml:"settings"`
}

// load reads the plugin's manifest and returns a function that builds the
// command to run it.
func load(dir string, cfg Config, log *slog.Logger, env ...string) (func() (*exec.Cmd, error), error) {
	if cfg.Name == "" || cfg.Name != filepath.Base(cfg.Name) {
		return nil, fmt.Errorf("invalid plugin name %q", cfg.Name)
	}
	pkg, err := toolpkg.Load(filepath.Join(dir, cfg.Name))
	if err != nil {
		return nil, fmt.Errorf("plugin %s: %w", cfg.Name, err)
	}
	if pkg.Kind != toolpkg.KindConnection {
		return nil, fmt.Errorf("plugin %s is of kind %q, not %q", cfg.Name, pkg.Kind, toolpkg.KindConnection)
	}
	settings := []byte("{}")
	if cfg.Settings != nil {
		if settings, err = json.Marshal(cfg.Settings); err != nil {
			return nil, fmt.Errorf("plugin %s: settings: %w", cfg.Name, err)
		}
	}
	env = append(env, EnvSettings+"="+string(settings))
	return func() (*exec.Cmd, error) { return pkg.Command(log, env...) }, nil
}

// Plugin is a running plugin.
type Plugin struct {
	stop context.CancelFunc
	done chan struct{}
}

// Start starts a plugin and keeps it running: if it
// exits, it is started again after a pause. Only a plugin that cannot be
// loaded or started at all is an error.
func Start(dir string, cfg Config, url string, log *slog.Logger) (*Plugin, error) {
	command, err := load(dir, cfg, log, EnvURL+"="+url)
	if err != nil {
		return nil, err
	}
	first, err := startProcess(command)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: %w", cfg.Name, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &Plugin{stop: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		supervise(ctx, cfg.Name, first, command, log)
	}()
	return p, nil
}

// Close stops the plugin and waits until it is gone.
func (p *Plugin) Close() {
	p.stop()
	<-p.done
}

// process is a running plugin process. Closing its stdin asks it to exit.
type process struct {
	cmd    *exec.Cmd
	stop   func() error
	exited chan error
}

func startProcess(command func() (*exec.Cmd, error)) (*process, error) {
	cmd, err := command()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = cmd.Stderr         // both go to the agent's log
	cmd.WaitDelay = 2 * time.Second // do not wait for its children to close them
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &process{cmd: cmd, stop: stdin.Close, exited: make(chan error, 1)}
	go func() { p.exited <- cmd.Wait() }()
	return p, nil
}

const (
	firstPause = time.Second
	maxPause   = 30 * time.Second
)

// supervise restarts the plugin whenever it exits, until ctx ends.
// The pause doubles each time, and starts over once a run lasts a while.
func supervise(ctx context.Context, name string, p *process,
	command func() (*exec.Cmd, error), log *slog.Logger) {

	pause := firstPause
	for {
		if p != nil {
			started := time.Now()
			select {
			case <-ctx.Done():
				p.stop()
				select {
				case <-p.exited:
				case <-time.After(3 * time.Second):
					p.cmd.Process.Kill()
					<-p.exited
				}
				return
			case err := <-p.exited:
				if time.Since(started) > maxPause {
					pause = firstPause
				}
				log.Warn("plugin exited; restarting", "plugin", name, "err", err, "in", pause)
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(2*pause, maxPause)

		var err error
		if p, err = startProcess(command); err != nil {
			log.Error("could not start plugin", "plugin", name, "err", err)
			p = nil
		}
	}
}
