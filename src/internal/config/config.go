// Package config loads the agent's YAML configuration.
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/twoletterai/agent/src/internal/tools"
)

// Config is agent.yaml.
type Config struct {
	// Listen is the address for HTTP and WebSocket clients.
	Listen string `yaml:"listen"`
	// TokenEnv names the environment variable holding the client token.
	// The token itself never goes in this file.
	TokenEnv string `yaml:"token_env"`

	Model     string `yaml:"model"`
	Effort    string `yaml:"effort"`
	MaxTokens int64  `yaml:"max_tokens"`
	MaxSteps  int    `yaml:"max_steps"`

	// SystemPrompt is added to the built-in system prompt.
	SystemPrompt string `yaml:"system_prompt"`

	MemoryDir    string       `yaml:"memory_dir"`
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

// Load reads path (if it exists) over the defaults. Relative paths in the
// file are taken relative to the file's directory.
func Load(path string) (*Config, error) {
	c := &Config{
		Listen:       "127.0.0.1:7700",
		TokenEnv:     "AGENT_TOKEN",
		Model:        "claude-opus-5-5",
		Effort:       "high",
		MaxTokens:    64000,
		MaxSteps:     50,
		MemoryDir:    "data/memory",
		MaxReadBytes: 256 * 1024,
	}
	c.Tools.Dir = "tools"

	base := "."
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := yaml.Unmarshal(raw, c); err != nil {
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
	c.Tools.Dir = rel(c.Tools.Dir)
	for i := range c.Files {
		c.Files[i].Path = rel(c.Files[i].Path)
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
	EnvModel        = "AGENT_MODEL"
	EnvEffort       = "AGENT_EFFORT"
	EnvMaxTokens    = "AGENT_MAX_TOKENS"
	EnvMaxSteps     = "AGENT_MAX_STEPS"
	EnvSystemPrompt = "AGENT_SYSTEM_PROMPT"
	EnvMemoryDir    = "AGENT_MEMORY_DIR"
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
	str(EnvModel, &c.Model)
	str(EnvEffort, &c.Effort)
	str(EnvSystemPrompt, &c.SystemPrompt)
	str(EnvMemoryDir, &c.MemoryDir)
	str(EnvToolsDir, &c.Tools.Dir)
	if err := num(EnvMaxTokens, &c.MaxTokens); err != nil {
		return err
	}
	steps := int64(c.MaxSteps)
	if err := num(EnvMaxSteps, &steps); err != nil {
		return err
	}
	c.MaxSteps = int(steps)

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
	switch c.Effort {
	case "low", "medium", "high", "xhigh", "max":
	default:
		return fmt.Errorf("effort must be low, medium, high, xhigh or max, not %q", c.Effort)
	}
	if c.MaxTokens <= 0 || c.MaxSteps <= 0 {
		return fmt.Errorf("max_tokens and max_steps must be positive")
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
