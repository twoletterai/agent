// Package toolpkg loads tool packages and exposes their tools.
//
// A tool package is a directory holding tool.yaml. It has one of two kinds:
//
//   - "instructions": only Markdown that teaches the model how to do
//     something with the tools it already has.
//   - "mcp": a program the agent starts and talks to over MCP on
//     stdin/stdout. Its tools are offered to the model as
//     <package>__<tool>. It may also carry instructions.
//
// A package runs only if the agent config names it in tools.enabled, so
// dropping a directory into the tools folder never runs code by itself.
// Setup scripts run only through `agent tool setup`, which shows the
// script and asks first.
package toolpkg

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

	"github.com/twoletterai/agent/src/internal/tools"
	"github.com/twoletterai/agent/src/pkg/mcp"
)

// ManifestFile is the name of a tool package's manifest.
const ManifestFile = "tool.yaml"

// Kinds of tool package.
const (
	KindInstructions = "instructions"
	KindMCP          = "mcp"
)

// Manifest is the contents of tool.yaml.
type Manifest struct {
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Description string `yaml:"description"`
	Kind        string `yaml:"kind"`
	// Instructions is a Markdown file in the package directory, added to the
	// system prompt. Defaults to INSTRUCTIONS.md if that file exists.
	Instructions string `yaml:"instructions"`
	// Run says how to start an mcp package. ${dir}, ${os} and ${arch} are
	// replaced in command and args.
	Run struct {
		Command string   `yaml:"command"`
		Args    []string `yaml:"args"`
	} `yaml:"run"`
	// Env is fixed environment for the package process.
	Env map[string]string `yaml:"env"`
	// Secrets are names of host environment variables passed to the package
	// process. The model never sees their values.
	Secrets []string `yaml:"secrets"`
	// Setup is a shell script in the package directory that prepares the
	// host (installs dependencies, downloads a binary, ...).
	Setup string `yaml:"setup"`
}

var validName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// Package is a loaded tool package.
type Package struct {
	Manifest
	Dir              string
	InstructionsText string

	log *slog.Logger

	mu     sync.Mutex
	client *mcp.Client
	tools  []mcp.Tool
}

// Load reads one tool package directory.
func Load(dir string) (*Package, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	p := &Package{Dir: abs}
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
			return nil, fmt.Errorf("tool package %s: kind mcp needs run.command", p.Name)
		}
	default:
		return nil, fmt.Errorf("tool package %s: kind must be %q or %q", p.Name, KindInstructions, KindMCP)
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
			return nil, fmt.Errorf("tool package %s: %w", p.Name, err)
		}
		p.InstructionsText = string(b)
	}
	return p, nil
}

// LoadAll reads every tool package under dir and returns those named in enabled.
// An enabled package that is missing or invalid is an error.
func LoadAll(dir string, enabled []string) ([]*Package, error) {
	want := map[string]bool{}
	for _, n := range enabled {
		want[n] = true
	}
	var out []*Package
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
		return nil, fmt.Errorf("tool package %q is enabled but was not found in %s", n, dir)
	}
	return out, nil
}

func (p *Package) expand(s string) string {
	return strings.NewReplacer("${dir}", p.Dir, "${os}", runtime.GOOS, "${arch}", runtime.GOARCH).Replace(s)
}

func (p *Package) command(ctx context.Context) (*exec.Cmd, error) {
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
	cmd.Stderr = &logWriter{log: p.log, pkg: p.Name}

	// A small, explicit environment: packages get only what they declare.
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
			return nil, fmt.Errorf("tool package %s needs the environment variable %s, which is not set", p.Name, k)
		}
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	return cmd, nil
}

// connect starts the package process if it is not running.
func (p *Package) connect(ctx context.Context) (*mcp.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		select {
		case <-p.client.Done():
			p.log.Warn("tool package process ended; restarting", "package", p.Name)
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
		return nil, fmt.Errorf("start tool package %s: %w", p.Name, err)
	}
	p.client = c
	return c, nil
}

// Close stops the package process.
func (p *Package) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.client.Close()
		p.client = nil
	}
}

// Start connects an mcp package and returns its tools wrapped for the
// registry. Instruction-only packages return no tools.
func (p *Package) Start(ctx context.Context, log *slog.Logger) ([]tools.Tool, error) {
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
		return nil, fmt.Errorf("tool package %s: list tools: %w", p.Name, err)
	}
	p.tools = list
	out := make([]tools.Tool, 0, len(list))
	for _, t := range list {
		var s tools.Schema
		if err := json.Unmarshal(t.InputSchema, &s); err != nil {
			return nil, fmt.Errorf("tool package %s: tool %s: bad input schema: %w", p.Name, t.Name, err)
		}
		if s.Properties == nil {
			s.Properties = map[string]any{}
		}
		out = append(out, &remoteTool{pkg: p, tool: t, schema: s})
	}
	return out, nil
}

// remoteTool is a tool served by a package process.
type remoteTool struct {
	pkg    *Package
	tool   mcp.Tool
	schema tools.Schema
}

func (t *remoteTool) Name() string { return t.pkg.Name + "__" + t.tool.Name }
func (t *remoteTool) Description() string {
	return fmt.Sprintf("[%s] %s", t.pkg.Name, t.tool.Description)
}
func (t *remoteTool) Schema() tools.Schema { return t.schema }

func (t *remoteTool) Call(ctx context.Context, in json.RawMessage) (string, error) {
	for attempt := 0; ; attempt++ {
		c, err := t.pkg.connect(ctx)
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
	log *slog.Logger
	pkg string
}

func (w *logWriter) Write(b []byte) (int, error) {
	if w.log != nil {
		for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			w.log.Info(line, "package", w.pkg, "stream", "stderr")
		}
	}
	return len(b), nil
}
