// Package config loads the agent's YAML configuration.
package config

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

// Config is agent.yaml.
type Config struct {
	// Listen is the address for HTTP and WebSocket clients.
	Listen string `yaml:"listen"`
	// TokenEnv names the environment variable holding the client token.
	// The token itself never goes in this file.
	TokenEnv string `yaml:"token_env"`

	// Models the agent may use. Clients pick one by name; DefaultModel is
	// used when they do not. See llm.ModelConfig for the fields.
	Models       []llm.ModelConfig `yaml:"models"`
	DefaultModel string            `yaml:"default_model"`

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
	SessionsDir  string       `yaml:"sessions_dir"`
	Files        []tools.Root `yaml:"files"`
	MaxReadBytes int64        `yaml:"max_read_bytes"`

	// Tools are tool packages: directories holding tool.yaml. Only the
	// packages named in Enabled run.
	Tools struct {
		Dir     string   `yaml:"dir"`
		Enabled []string `yaml:"enabled"`
	} `yaml:"tools"`

	// Token is read from TokenEnv at load time.
	Token string `yaml:"-"`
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
//  2. the file at path, if path is not "" (relative paths in it are taken
//     relative to the file's folder);
//  3. the AGENT_* environment variables.
//
// It then checks the result.
func Load(path string) (*Config, error) {
	c := defaults()
	if path != "" {
		if err := c.readFile(path); err != nil {
			return nil, err
		}
		c.makePathsRelativeTo(filepath.Dir(path))
	}

	if len(c.Models) == 0 {
		c.Models = []llm.ModelConfig{DefaultModel}
	}
	if c.DefaultModel == "" {
		c.DefaultModel = c.Models[0].Name
	}

	if err := c.applyEnv(os.LookupEnv); err != nil {
		return nil, err
	}
	c.Token = os.Getenv(c.TokenEnv)

	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func defaults() *Config {
	c := &Config{
		Listen:       "127.0.0.1:7700",
		TokenEnv:     "AGENT_TOKEN",
		MaxSteps:     50,
		MaxEvents:    10000,
		MemoryDir:    "data/memory",
		SessionsDir:  "data/sessions",
		MaxReadBytes: 256 * 1024,
	}
	c.Tools.Dir = "tools"
	return c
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
		if path == "" || filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(base, path)
	}
	c.MemoryDir = join(c.MemoryDir)
	c.SessionsDir = join(c.SessionsDir)
	c.Tools.Dir = join(c.Tools.Dir)
	for i := range c.Files {
		c.Files[i].Path = join(c.Files[i].Path)
	}
}

// Environment variables that override settings from the file. Paths given
// this way are relative to the working directory, not the config file.
const (
	EnvListen       = "AGENT_LISTEN"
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
// The file allowlist and the model list cannot be set this way: they say
// what the agent can reach, and belong in a reviewed file.
func (c *Config) applyEnv(lookup func(string) (string, bool)) error {
	setString(lookup, EnvListen, &c.Listen)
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
	if !names[c.DefaultModel] {
		return fmt.Errorf("default model %q is not one of the configured models", c.DefaultModel)
	}
	if c.Token == "" && !IsLoopback(c.Listen) {
		return fmt.Errorf("listen address %s is reachable from other machines: set a client token in $%s",
			c.Listen, c.TokenEnv)
	}
	return nil
}

// IsLoopback reports whether addr only accepts local connections.
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
