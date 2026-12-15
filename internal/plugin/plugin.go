// Package plugin loads plugin packages and exposes their tools.
//
// A plugin is a directory holding plugin.yaml. It has one of two kinds:
//
//   - "instructions": only Markdown that teaches the model how to do
//     something with the tools it already has.
//   - "mcp": a program the agent starts and talks to over MCP on
//     stdin/stdout. Its tools are offered to the model as
//     <plugin>__<tool>. It may also carry instructions.
//
// A plugin runs only if the agent config names it in plugins.enabled, so
// dropping a directory into the plugins folder never runs code by itself.
// Setup scripts run only through `agent plugin setup`, which shows the
// script and asks first.
package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/twoletterai/agent/internal/tools"
	"github.com/twoletterai/agent/pkg/mcp"
)

// ManifestFile is the name of a plugin's manifest.
const ManifestFile = "plugin.yaml"

// Kinds of plugin.
const (
	KindInstructions = "instructions"
	KindMCP          = "mcp"
)

// Manifest is the contents of plugin.yaml.
type Manifest struct {
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Description string `yaml:"description"`
	Kind        string `yaml:"kind"`
	// Instructions is a Markdown file in the plugin directory, added to the
	// system prompt. Defaults to INSTRUCTIONS.md if that file exists.
	Instructions string `yaml:"instructions"`
	// Run says how to start an mcp plugin. ${dir}, ${os} and ${arch} are
	// replaced in command and args.
	Run struct {
		Command string   `yaml:"command"`
		Args    []string `yaml:"args"`
	} `yaml:"run"`
	// Env is fixed environment for the plugin process.
	Env map[string]string `yaml:"env"`
	// Secrets are names of host environment variables passed to the plugin
	// process. The model never sees their values.
	Secrets []string `yaml:"secrets"`
	// Setup is a shell script in the plugin directory that prepares the
	// host (installs dependencies, downloads a binary, ...).
	Setup string `yaml:"setup"`
}

var validName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// Plugin is a loaded plugin.
type Plugin struct {
	Manifest
	Dir              string
	InstructionsText string

	log *slog.Logger

	mu     sync.Mutex
	client *mcp.Client
	tools  []mcp.Tool
}

// Load reads one plugin directory.
func Load(dir string) (*Plugin, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	p := &Plugin{Dir: abs}
	if err := yaml.Unmarshal(raw, &p.Manifest); err != nil {
		return nil, fmt.Errorf("%s: %w", ManifestFile, err)
	}
	if !validName.MatchString(p.Name) {
		return nil, fmt.Errorf("%s: name %q must be lowercase letters, digits, - or _", dir, p.Name)
	}
	switch p.Kind {
	case KindInstructions:
	case KindMCP:
		if p.Run.Command == "" {
			return nil, fmt.Errorf("plugin %s: kind mcp needs run.command", p.Name)
		}
	default:
		return nil, fmt.Errorf("plugin %s: kind must be %q or %q", p.Name, KindInstructions, KindMCP)
	}
	instr := p.Instructions
	if instr == "" {
		if _, err := os.Stat(filepath.Join(dir, "INSTRUCTIONS.md")); err == nil {
			instr = "INSTRUCTIONS.md"
		}
	}
	if instr != "" {
		b, err := os.ReadFile(filepath.Join(dir, filepath.Clean("/"+instr)))
		if err != nil {
			return nil, fmt.Errorf("plugin %s: %w", p.Name, err)
		}
		p.InstructionsText = string(b)
	}
	return p, nil
}

// LoadAll reads every plugin under dir and returns those named in enabled.
// An enabled plugin that is missing or invalid is an error.
func LoadAll(dir string, enabled []string) ([]*Plugin, error) {
	want := map[string]bool{}
	for _, n := range enabled {
		want[n] = true
	}
	var out []*Plugin
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := Load(filepath.Join(dir, e.Name()))
		if err != nil {
			if want[e.Name()] {
				return nil, err
			}
			continue
		}
		if want[p.Name] {
			out = append(out, p)
			delete(want, p.Name)
		}
	}
	for n := range want {
		return nil, fmt.Errorf("plugin %q is enabled but was not found in %s", n, dir)
	}
	return out, nil
}

func (p *Plugin) expand(s string) string {
	return strings.NewReplacer("${dir}", p.Dir, "${os}", runtime.GOOS, "${arch}", runtime.GOARCH).Replace(s)
}

func (p *Plugin) command(ctx context.Context) (*exec.Cmd, error) {
	name := p.expand(p.Run.Command)
	if strings.HasPrefix(name, "./") {
		name = filepath.Join(p.Dir, name)
	}
	args := make([]string, len(p.Run.Args))
	for i, a := range p.Run.Args {
		args[i] = p.expand(a)
	}
	// Not CommandContext: the process outlives any single request and is
	// stopped by Close.
	cmd := exec.Command(name, args...)
	cmd.Dir = p.Dir
	cmd.Stderr = &logWriter{log: p.log, plugin: p.Name}

	// A small, explicit environment: plugins get only what they declare.
	env := []string{}
	for _, k := range []string{"PATH", "HOME", "LANG", "TMPDIR", "USER"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range p.Env {
		env = append(env, k+"="+p.expand(v))
	}
	for _, k := range p.Secrets {
		v, ok := os.LookupEnv(k)
		if !ok {
			return nil, fmt.Errorf("plugin %s needs the environment variable %s, which is not set", p.Name, k)
		}
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	return cmd, nil
}

// connect starts the plugin process if it is not running.
func (p *Plugin) connect(ctx context.Context) (*mcp.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		select {
		case <-p.client.Done():
			p.log.Warn("plugin process ended; restarting", "plugin", p.Name)
			p.client = nil
		default:
			return p.client, nil
		}
	}
	cmd, err := p.command(ctx)
	if err != nil {
		return nil, err
	}
	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := mcp.StartProcess(startCtx, cmd)
	if err != nil {
		return nil, fmt.Errorf("start plugin %s: %w", p.Name, err)
	}
	p.client = c
	return c, nil
}

// Close stops the plugin process.
func (p *Plugin) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.client.Close()
		p.client = nil
	}
}

// Start connects an mcp plugin and returns its tools wrapped for the
// registry. Instruction-only plugins return no tools.
func (p *Plugin) Start(ctx context.Context, log *slog.Logger) ([]tools.Tool, error) {
	p.log = log
	if p.Kind != KindMCP {
		return nil, nil
	}
	c, err := p.connect(ctx)
	if err != nil {
		return nil, err
	}
	list, err := c.ListTools(ctx)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: list tools: %w", p.Name, err)
	}
	p.tools = list
	out := make([]tools.Tool, 0, len(list))
	for _, t := range list {
		var s tools.Schema
		if err := json.Unmarshal(t.InputSchema, &s); err != nil {
			return nil, fmt.Errorf("plugin %s: tool %s: bad input schema: %w", p.Name, t.Name, err)
		}
		if s.Properties == nil {
			s.Properties = map[string]any{}
		}
		out = append(out, &remoteTool{plugin: p, tool: t, schema: s})
	}
	return out, nil
}

// remoteTool is a tool served by a plugin process.
type remoteTool struct {
	plugin *Plugin
	tool   mcp.Tool
	schema tools.Schema
}

func (t *remoteTool) Name() string { return t.plugin.Name + "__" + t.tool.Name }
func (t *remoteTool) Description() string {
	return fmt.Sprintf("[plugin %s] %s", t.plugin.Name, t.tool.Description)
}
func (t *remoteTool) Schema() tools.Schema { return t.schema }

func (t *remoteTool) Call(ctx context.Context, in json.RawMessage) (string, error) {
	for attempt := 0; ; attempt++ {
		c, err := t.plugin.connect(ctx)
		if err != nil {
			return "", err
		}
		res, err := c.CallTool(ctx, t.tool.Name, in)
		if err != nil {
			// The process died mid-call: restart once and retry.
			select {
			case <-c.Done():
				if attempt == 0 && ctx.Err() == nil {
					continue
				}
			default:
			}
			return "", err
		}
		if res.IsError {
			return "", fmt.Errorf("%s", res.Text())
		}
		return res.Text(), nil
	}
}

type logWriter struct {
	log    *slog.Logger
	plugin string
}

func (w *logWriter) Write(b []byte) (int, error) {
	if w.log != nil {
		for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			w.log.Info(line, "plugin", w.plugin, "stream", "stderr")
		}
	}
	return len(b), nil
}
