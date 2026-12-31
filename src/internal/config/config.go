// Package config loads the agent's YAML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/paths"
	"github.com/twoletterai/agent/src/internal/plugin"
	"github.com/twoletterai/agent/src/internal/tools"
)

// Config is agent.yaml.
type Config struct {
	// Name is what people call this agent. Computer is what they call the
	// machine it runs on; the default is its host name.
	Name     string `yaml:"name"`
	Computer string `yaml:"computer"`
	// IDFile holds the agent's permanent id. It is made on first use.
	IDFile string `yaml:"id_file"`

	// Listen is the address for WebSocket clients.
	Listen string `yaml:"listen"`
	// TokenFile holds the client token. It is made on first use. The default
	// is ~/.config/agent/tokens/<name>.
	// $AGENT_TOKEN is used instead if set.
	TokenFile string `yaml:"token_file"`

	// Models the agent may use. Clients pick one by name; DefaultModel is
	// used when they do not. See llm.ModelConfig for the fields.
	Models       []llm.ModelConfig `yaml:"models"`
	DefaultModel string            `yaml:"default_model"`

	// DelegateTo names models that the others may hand tasks to, for
	// example a remote one that helps a local one. Empty turns this off.
	DelegateTo []string `yaml:"delegate_to"`

	// MaxSteps caps model calls per turn.
	MaxSteps int `yaml:"max_steps"`

	// MaxEvents is how many events each session keeps for clients to
	// replay, in memory and on disk. Older streamed text is merged first,
	// so it covers many turns. The log holds up to twice this before it
	// compacts.
	MaxEvents int `yaml:"max_events"`

	// SystemPrompt is added to the built-in system prompt.
	SystemPrompt string `yaml:"system_prompt"`

	MemoryDir string `yaml:"memory_dir"`
	// SessionsDir is where conversations are saved, so they survive a
	// restart. Set it to "" to keep sessions in memory only.
	SessionsDir string `yaml:"sessions_dir"`
	// Files are the folders the file tools reach. BlockFiles are regular
	// expressions for paths they refuse even there.
	Files        []tools.Root `yaml:"files"`
	BlockFiles   []string     `yaml:"block_files"`
	MaxReadBytes int64        `yaml:"max_read_bytes"`

	// Commands is the run_command tool. With no lists, it runs anything.
	// See command.Rules for how Block and Allow work.
	Commands struct {
		Enabled bool     `yaml:"enabled"`
		Dir     string   `yaml:"dir"`
		Block   []string `yaml:"block"`
		Allow   []string `yaml:"allow"`
	} `yaml:"commands"`

	// RulesFile holds the owner's rules in plain words, for the model. The
	// default is RULES.md beside agent.yaml, if there is one.
	RulesFile string `yaml:"rules_file"`

	// Tools are tool packages: directories holding tool.yaml. Only the
	// packages named in Enabled run.
	Tools struct {
		Dir     string   `yaml:"dir"`
		Enabled []string `yaml:"enabled"`
	} `yaml:"tools"`

	// Plugins give clients other ways to connect. See internal/plugin.
	Plugins struct {
		Dir     string          `yaml:"dir"`
		Enabled []plugin.Config `yaml:"enabled"`
	} `yaml:"plugins"`

	// Token is $AGENT_TOKEN.
	Token string `yaml:"-"`
	// Rules is what RulesFile holds.
	Rules string `yaml:"-"`
	// Path is the config file, or "" if there is none.
	Path string `yaml:"-"`
}

// DefaultModel is used when the config lists no models.
var DefaultModel = llm.ModelConfig{
	Name:     "claude",
	Provider: llm.ProviderAnthropic,
	Model:    "claude-opus-5-5",
	Effort:   "high",
}

// Load builds the configuration, in this order:
//
//  1. the built-in defaults;
//  2. the file at path, if path is not "";
//  3. the AGENT_* environment variables.
//
// Relative paths are taken from the file's folder, or from ~/.config/agent if
// there is no file. Load then checks the result.
func Load(path string) (*Config, error) {
	c := defaults()
	c.Path = path
	base := filepath.Dir(path)
	if path != "" {
		if err := c.readFile(path); err != nil {
			return nil, err
		}
	} else {
		var err error
		if base, err = paths.ConfigDir(); err != nil {
			return nil, err
		}
	}
	c.makePathsRelativeTo(base)

	if len(c.Models) == 0 {
		c.Models = []llm.ModelConfig{DefaultModel}
	}
	if c.DefaultModel == "" {
		c.DefaultModel = c.Models[0].Name
	}

	if err := c.applyEnv(os.LookupEnv); err != nil {
		return nil, err
	}
	c.Token = os.Getenv(EnvToken)
	if c.Computer == "" {
		host, err := os.Hostname()
		if err != nil {
			return nil, fmt.Errorf("could not get the host name; set computer: %w", err)
		}
		c.Computer = strings.TrimSuffix(host, ".local") // macOS adds it
	}

	if err := c.validate(); err != nil {
		return nil, err
	}
	if c.TokenFile == "" {
		var err error
		if c.TokenFile, err = paths.TokenFile(c.Name); err != nil {
			return nil, err
		}
	}
	if err := c.readRules(base); err != nil {
		return nil, err
	}
	return c, nil
}

func defaults() *Config {
	c := &Config{
		Listen:       "127.0.0.1:7700",
		Name:         "agent",
		IDFile:       "data/id",
		MaxSteps:     50,
		MaxEvents:    10000,
		MemoryDir:    "data/memory",
		SessionsDir:  "data/sessions",
		MaxReadBytes: 256 * 1024,
	}
	c.Tools.Dir = "tools"
	c.Plugins.Dir = "plugins"
	c.Commands.Enabled = true
	c.Commands.Dir = "~"
	return c
}

// readRules reads the rules file. One that is named must exist, so that a
// typo does not silently drop the owner's rules.
func (c *Config) readRules(base string) error {
	named := c.RulesFile != ""
	if !named {
		c.RulesFile = filepath.Join(base, "RULES.md")
	}
	data, err := os.ReadFile(c.RulesFile)
	if errors.Is(err, os.ErrNotExist) && !named {
		return nil
	}
	if err != nil {
		return fmt.Errorf("rules file: %w", err)
	}
	c.Rules = strings.TrimSpace(string(data))
	return nil
}

// readFile reads a YAML config file over c. A key c does not know is an
// error, so a misspelled or outdated setting is not silently ignored.
func (c *Config) readFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(c); err != nil && err != io.EOF { // EOF: an empty file
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// makePathsRelativeTo joins base to every relative path in c.
func (c *Config) makePathsRelativeTo(base string) {
	join := func(path string) string {
		path = paths.ExpandHome(path)
		if path == "" || filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(base, path)
	}
	c.MemoryDir = join(c.MemoryDir)
	c.SessionsDir = join(c.SessionsDir)
	c.Tools.Dir = join(c.Tools.Dir)
	c.Plugins.Dir = join(c.Plugins.Dir)
	c.TokenFile = join(c.TokenFile)
	c.RulesFile = join(c.RulesFile)
	c.Commands.Dir = join(c.Commands.Dir)
	c.IDFile = join(c.IDFile)
	for i := range c.Files {
		c.Files[i].Path = join(c.Files[i].Path)
	}
}

// Environment variables that override settings from the file. Paths given
// this way are relative to the working directory, not the config file.
const (
	EnvName         = "AGENT_NAME"
	EnvComputer     = "AGENT_COMPUTER"
	EnvListen       = "AGENT_LISTEN"
	EnvToken        = "AGENT_TOKEN"
	EnvTokenFile    = "AGENT_TOKEN_FILE"
	EnvRulesFile    = "AGENT_RULES_FILE"
	EnvPluginsDir   = "AGENT_PLUGINS_DIR"
	EnvModel        = "AGENT_MODEL" // name of the default model
	EnvMaxSteps     = "AGENT_MAX_STEPS"
	EnvMaxEvents    = "AGENT_MAX_EVENTS"
	EnvSystemPrompt = "AGENT_SYSTEM_PROMPT"
	EnvMemoryDir    = "AGENT_MEMORY_DIR"
	EnvSessionsDir  = "AGENT_SESSIONS_DIR"
	EnvToolsDir     = "AGENT_TOOLS_DIR"
	EnvToolsEnabled = "AGENT_TOOLS_ENABLED" // comma-separated; set but empty enables none
)

// applyEnv overrides settings with the AGENT_* variables that are set.
// lookup is os.LookupEnv, or a fake in tests.
//
// The file allowlist, the command lists and the model list cannot be set this way: they say
// what the agent can reach, and belong in a reviewed file.
func (c *Config) applyEnv(lookup func(string) (string, bool)) error {
	setString(lookup, EnvName, &c.Name)
	setString(lookup, EnvComputer, &c.Computer)
	setString(lookup, EnvListen, &c.Listen)
	setString(lookup, EnvTokenFile, &c.TokenFile)
	setString(lookup, EnvRulesFile, &c.RulesFile)
	setString(lookup, EnvPluginsDir, &c.Plugins.Dir)
	setString(lookup, EnvModel, &c.DefaultModel)
	setString(lookup, EnvSystemPrompt, &c.SystemPrompt)
	setString(lookup, EnvMemoryDir, &c.MemoryDir)
	setString(lookup, EnvSessionsDir, &c.SessionsDir)
	setString(lookup, EnvToolsDir, &c.Tools.Dir)

	if err := setInt(lookup, EnvMaxSteps, &c.MaxSteps); err != nil {
		return err
	}
	if err := setInt(lookup, EnvMaxEvents, &c.MaxEvents); err != nil {
		return err
	}

	// Set but empty means "enable none", so it can turn off packages the
	// file enables.
	if value, ok := lookup(EnvToolsEnabled); ok {
		c.Tools.Enabled = nil
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				c.Tools.Enabled = append(c.Tools.Enabled, name)
			}
		}
	}
	return nil
}

// setString sets *dst from a variable that is set and not empty.
func setString(lookup func(string) (string, bool), name string, dst *string) {
	if value, ok := lookup(name); ok && value != "" {
		*dst = value
	}
}

// setInt sets *dst from a variable that is set and not empty.
func setInt(lookup func(string) (string, bool), name string, dst *int) error {
	value, ok := lookup(name)
	if !ok || value == "" {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return fmt.Errorf("%s must be a whole number, not %q", name, value)
	}
	*dst = n
	return nil
}

// validate reports settings that cannot work, or are unsafe.
func (c *Config) validate() error {
	// The name is also a file name; see paths.TokenFile.
	if !validLabel(c.Name) || strings.ContainsAny(c.Name, `/\`) || c.Name[0] == '.' {
		return fmt.Errorf("name must be 1 to 64 printable characters, with no slashes or leading dot, not %q", c.Name)
	}
	if !validLabel(c.Computer) {
		return fmt.Errorf("computer must be 1 to 64 printable characters, not %q", c.Computer)
	}
	if c.MaxSteps <= 0 {
		return fmt.Errorf("max_steps must be positive")
	}
	if c.MaxEvents < 100 {
		return fmt.Errorf("max_events must be at least 100")
	}
	names := map[string]bool{}
	for i := range c.Models {
		model := &c.Models[i] // Validate fills in defaults, so not a copy
		if err := model.Validate(); err != nil {
			return err
		}
		if names[model.Name] {
			return fmt.Errorf("model %q is listed twice", model.Name)
		}
		names[model.Name] = true
	}
	for _, name := range c.DelegateTo {
		if !names[name] {
			return fmt.Errorf("delegate_to: %q is not one of the configured models", name)
		}
	}
	if !names[c.DefaultModel] {
		return fmt.Errorf("default model %q is not one of the configured models", c.DefaultModel)
	}
	return nil
}

// validLabel reports whether s can name an agent or a computer.
func validLabel(s string) bool {
	if s == "" || strings.TrimSpace(s) != s || utf8.RuneCountInString(s) > 64 {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}
