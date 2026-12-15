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

// Load reads path (if it exists) over the defaults. Relative paths in the
// file are taken relative to the file's directory.
func Load(path string) (*Config, error) {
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

	base := "."
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true) // a misspelled or outdated key is an error, not ignored
		if err := dec.Decode(c); err != nil && err != io.EOF {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		base = filepath.Dir(path)
	}
	rel := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(base, p)
	}
	c.MemoryDir = rel(c.MemoryDir)
	c.SessionsDir = rel(c.SessionsDir)
	c.Tools.Dir = rel(c.Tools.Dir)
	for i := range c.Files {
		c.Files[i].Path = rel(c.Files[i].Path)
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
	return c, c.validate()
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

// applyEnv overrides settings with the AGENT_* variables that are set. The
// file allowlist is deliberately not overridable: it is a list of paths with
// permissions, and belongs in a reviewed file.
func (c *Config) applyEnv(lookup func(string) (string, bool)) error {
	str := func(name string, dst *string) {
		if v, ok := lookup(name); ok && v != "" {
			*dst = v
		}
	}
	num := func(name string, dst *int64) error {
		v, ok := lookup(name)
		if !ok || v == "" {
			return nil
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return fmt.Errorf("%s must be a whole number, not %q", name, v)
		}
		*dst = n
		return nil
	}

	str(EnvListen, &c.Listen)
	str(EnvModel, &c.DefaultModel)
	str(EnvSystemPrompt, &c.SystemPrompt)
	str(EnvMemoryDir, &c.MemoryDir)
	str(EnvSessionsDir, &c.SessionsDir)
	str(EnvToolsDir, &c.Tools.Dir)
	steps := int64(c.MaxSteps)
	if err := num(EnvMaxSteps, &steps); err != nil {
		return err
	}
	c.MaxSteps = int(steps)
	events := int64(c.MaxEvents)
	if err := num(EnvMaxEvents, &events); err != nil {
		return err
	}
	c.MaxEvents = int(events)

	if v, ok := lookup(EnvToolsEnabled); ok {
		c.Tools.Enabled = nil
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				c.Tools.Enabled = append(c.Tools.Enabled, name)
			}
		}
	}
	return nil
}

func (c *Config) validate() error {
	if c.MaxSteps <= 0 {
		return fmt.Errorf("max_steps must be positive")
	}
	if c.MaxEvents < 100 {
		return fmt.Errorf("max_events must be at least 100")
	}
	names := map[string]bool{}
	for i := range c.Models {
		if err := c.Models[i].Validate(); err != nil {
			return err
		}
		if names[c.Models[i].Name] {
			return fmt.Errorf("model %q is listed twice", c.Models[i].Name)
		}
		names[c.Models[i].Name] = true
	}
	if !names[c.DefaultModel] {
		return fmt.Errorf("default model %q is not one of the configured models", c.DefaultModel)
	}
	if c.Token == "" && !IsLoopback(c.Listen) {
		return fmt.Errorf("listen address %s is reachable from other machines: set a client token in $%s", c.Listen, c.TokenEnv)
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
