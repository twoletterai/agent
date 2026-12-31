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
	"errors"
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

// Names of the manifest: a tool package has the first, a plugin (see
// internal/plugin) the second.
const (
	ManifestFile       = "tool.yaml"
	PluginManifestFile = "plugin.yaml"
)

// Kinds of tool package, then the kind of a plugin.
const (
	KindInstructions = "instructions"
	KindMCP          = "mcp"

	KindConnection = "connection"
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
	Dir              string // absolute
	InstructionsText string // the instructions file's content, or ""

	log *slog.Logger

	mu     sync.Mutex  // guards client
	client *mcp.Client // the running process; nil until started
}

// Load reads one tool package or plugin folder.
func Load(dir string) (*Package, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	manifest := ManifestFile
	raw, err := os.ReadFile(filepath.Join(abs, manifest))
	if errors.Is(err, os.ErrNotExist) {
		manifest = PluginManifestFile
		raw, err = os.ReadFile(filepath.Join(abs, manifest))
	}
	if err != nil {
		return nil, err
	}

	p := &Package{Dir: abs}
	if err := yaml.Unmarshal(raw, &p.Manifest); err != nil {
		return nil, fmt.Errorf("%s: %w", manifest, err)
	}
	isPlugin := p.Kind == KindConnection
	if isPlugin != (manifest == PluginManifestFile) {
		return nil, fmt.Errorf("%s: kind %q does not belong in %s", dir, p.Kind, manifest)
	}
	if err := p.Manifest.check(dir); err != nil {
		return nil, err
	}
	if p.InstructionsText, err = p.readInstructions(); err != nil {
		return nil, fmt.Errorf("tool package %s: %w", p.Name, err)
	}
	return p, nil
}

// check reports a manifest that cannot work.
func (m *Manifest) check(dir string) error {
	if !validName.MatchString(m.Name) {
		return fmt.Errorf("%s: name %q must be lowercase letters, digits, - or _", dir, m.Name)
	}
	switch m.Kind {
	case KindInstructions:
		return nil
	case KindMCP, KindConnection:
		if m.Run.Command == "" {
			return fmt.Errorf("tool package %s: kind %s needs run.command", m.Name, m.Kind)
		}
		return nil
	default:
		return fmt.Errorf("tool package %s: kind must be %q or %q", m.Name, KindInstructions, KindMCP)
	}
}

// readInstructions returns the package's instructions: the file the
// manifest names, else INSTRUCTIONS.md if there is one, else "".
func (p *Package) readInstructions() (string, error) {
	name := p.Instructions
	if name == "" {
		if _, err := os.Stat(filepath.Join(p.Dir, "INSTRUCTIONS.md")); err != nil {
			return "", nil
		}
		name = "INSTRUCTIONS.md"
	}
	// Cleaning "/"+name keeps the path inside the package folder, even if
	// the manifest says "../../etc/passwd".
	data, err := os.ReadFile(filepath.Join(p.Dir, filepath.Clean("/"+name)))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// LoadAll reads the tool packages under dir that enabled names. A
// package named in enabled that is missing or invalid is an error; other
// folders are skipped.
func LoadAll(dir string, enabled []string) ([]*Package, error) {
	wanted := map[string]bool{}
	for _, name := range enabled {
		wanted[name] = true
	}

	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	var loaded []*Package
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		p, err := Load(filepath.Join(dir, entry.Name()))
		if err != nil {
			if wanted[entry.Name()] {
				return nil, err
			}
			continue
		}
		if wanted[p.Name] {
			loaded = append(loaded, p)
			delete(wanted, p.Name)
		}
	}

	for name := range wanted {
		return nil, fmt.Errorf("tool package %q is enabled but was not found in %s", name, dir)
	}
	return loaded, nil
}

// expand replaces ${dir}, ${os} and ${arch} in a manifest value.
func (p *Package) expand(s string) string {
	return strings.NewReplacer(
		"${dir}", p.Dir,
		"${os}", runtime.GOOS,
		"${arch}", runtime.GOARCH,
	).Replace(s)
}

// command builds the command that starts the package's process.
func (p *Package) command() (*exec.Cmd, error) {
	program := p.expand(p.Run.Command)
	if strings.HasPrefix(program, "./") {
		program = filepath.Join(p.Dir, program)
	}
	args := make([]string, len(p.Run.Args))
	for i, arg := range p.Run.Args {
		args[i] = p.expand(arg)
	}
	env, err := p.environment()
	if err != nil {
		return nil, err
	}

	// Not exec.CommandContext: the process outlives any one request, and
	// Close stops it.
	cmd := exec.Command(program, args...)
	cmd.Dir = p.Dir
	cmd.Env = env
	cmd.Stderr = &logWriter{log: p.log, pkg: p.Name}
	return cmd, nil
}

// Command builds the command that starts a plugin, with extra environment
// variables. Its stderr goes to log.
func (p *Package) Command(log *slog.Logger, env ...string) (*exec.Cmd, error) {
	p.log = log
	cmd, err := p.command()
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Env, env...)
	return cmd, nil
}

// environment is the package process's environment. It is kept small: a
// few basics from the agent's own environment, then only what the
// manifest declares.
func (p *Package) environment() ([]string, error) {
	var env []string
	for _, name := range []string{"PATH", "HOME", "LANG", "TMPDIR", "USER"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	for name, value := range p.Env {
		env = append(env, name+"="+p.expand(value))
	}
	for _, name := range p.Secrets {
		value, ok := os.LookupEnv(name)
		if !ok {
			return nil, fmt.Errorf("tool package %s needs the environment variable %s, which is not set",
				p.Name, name)
		}
		env = append(env, name+"="+value)
	}
	return env, nil
}

// connect returns a connection to the package's process, starting the
// process if it is not running (or has died).
func (p *Package) connect(ctx context.Context) (*mcp.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.client != nil && !hasEnded(p.client) {
		return p.client, nil
	}
	if p.client != nil {
		p.log.Warn("tool package process ended; restarting", "package", p.Name)
		p.client = nil
	}

	cmd, err := p.command()
	if err != nil {
		return nil, err
	}
	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := mcp.StartProcess(startCtx, cmd)
	if err != nil {
		return nil, fmt.Errorf("start tool package %s: %w", p.Name, err)
	}
	p.client = client
	return client, nil
}

// hasEnded reports whether a connection has ended. nil counts as not
// ended, as there is nothing to restart.
func hasEnded(client *mcp.Client) bool {
	if client == nil {
		return false
	}
	select {
	case <-client.Done():
		return true
	default:
		return false
	}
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

// Start starts an mcp package's process and returns its tools, ready for
// the registry. An instructions package has no tools.
func (p *Package) Start(ctx context.Context, log *slog.Logger) ([]tools.Tool, error) {
	p.log = log
	switch p.Kind {
	case KindMCP:
	case KindInstructions:
		return nil, nil
	default:
		return nil, fmt.Errorf("%s is a plugin: name it under plugins.enabled, not tools.enabled", p.Name)
	}

	client, err := p.connect(ctx)
	if err != nil {
		return nil, err
	}
	list, err := client.ListTools(ctx)
	if err != nil {
		return nil, fmt.Errorf("tool package %s: list tools: %w", p.Name, err)
	}

	out := make([]tools.Tool, 0, len(list))
	for _, tool := range list {
		var schema tools.Schema
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			return nil, fmt.Errorf("tool package %s: tool %s: bad input schema: %w", p.Name, tool.Name, err)
		}
		if schema.Properties == nil {
			schema.Properties = map[string]any{}
		}
		out = append(out, &remoteTool{pkg: p, tool: tool, schema: schema})
	}
	return out, nil
}

// remoteTool is a tool served by a package process. The model sees it as
// <package>__<tool>.
type remoteTool struct {
	pkg    *Package
	tool   mcp.Tool
	schema tools.Schema
}

func (t *remoteTool) Name() string {
	return t.pkg.Name + "__" + t.tool.Name
}

func (t *remoteTool) Description() string {
	return fmt.Sprintf("[%s] %s", t.pkg.Name, t.tool.Description)
}

func (t *remoteTool) Schema() tools.Schema {
	return t.schema
}

func (t *remoteTool) Call(ctx context.Context, input json.RawMessage) (string, error) {
	client, result, err := t.callOnce(ctx, input)
	if err != nil && hasEnded(client) && ctx.Err() == nil {
		// The process died during the call. Try once more: connect
		// starts a new process.
		_, result, err = t.callOnce(ctx, input)
	}
	if err != nil {
		return "", err
	}
	if result.IsError {
		return "", errors.New(result.Text())
	}
	return result.Text(), nil
}

// callOnce connects and makes the call. It returns the connection it used,
// or nil if it could not connect.
func (t *remoteTool) callOnce(ctx context.Context, input json.RawMessage) (
	*mcp.Client, mcp.CallResult, error) {

	client, err := t.pkg.connect(ctx)
	if err != nil {
		return nil, mcp.CallResult{}, err
	}
	result, err := client.CallTool(ctx, t.tool.Name, input)
	return client, result, err
}

// logWriter sends a package process's stderr to the agent's log, a line
// at a time.
type logWriter struct {
	log *slog.Logger
	pkg string
}

func (w *logWriter) Write(data []byte) (int, error) {
	if w.log != nil {
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			w.log.Info(line, "package", w.pkg, "stream", "stderr")
		}
	}
	return len(data), nil
}
