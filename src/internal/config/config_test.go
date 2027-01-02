package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnvOverridesFile(t *testing.T) {
	p := writeConfig(t, `
models:
  - {name: opus, provider: anthropic, model: claude-opus-5-5}
  - {name: local, provider: openai, model: qwen3, base_url: "http://127.0.0.1:8080/v1"}
max_steps: 5
tools:
  dir: tools
  enabled: [a, b]
`)
	t.Setenv("AGENT_MODEL", "local")
	t.Setenv("AGENT_TOOLS_ENABLED", " hostinfo , s3 ,")
	t.Setenv("AGENT_MEMORY_DIR", "/var/lib/agent/memory")

	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.DefaultModel != "local" {
		t.Errorf("default model %q", c.DefaultModel)
	}
	if c.MaxSteps != 5 {
		t.Errorf("unset variable changed max_steps to %d", c.MaxSteps)
	}
	if !reflect.DeepEqual(c.Tools.Enabled, []string{"hostinfo", "s3"}) {
		t.Errorf("tools enabled = %q", c.Tools.Enabled)
	}
	if c.MemoryDir != "/var/lib/agent/memory" {
		t.Errorf("memory dir = %q", c.MemoryDir)
	}
	// A path from the file stays relative to the file.
	if c.Tools.Dir != filepath.Join(filepath.Dir(p), "tools") {
		t.Errorf("tools dir = %q", c.Tools.Dir)
	}
	// Defaults are filled in per provider.
	if c.Models[0].MaxTokens != 64000 || c.Models[1].MaxTokens != 8192 {
		t.Errorf("max_tokens defaults: %d, %d", c.Models[0].MaxTokens, c.Models[1].MaxTokens)
	}
}

func TestModelDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Models) != 1 || c.DefaultModel != "claude" || c.Models[0].Model != "claude-opus-5-5" {
		t.Fatalf("models=%+v default=%q", c.Models, c.DefaultModel)
	}
}

func TestModelConfigErrors(t *testing.T) {
	for name, body := range map[string]string{
		"unknown default":  "models: [{name: a, provider: anthropic, model: m}]\ndefault_model: b\n",
		"unknown delegate": "models: [{name: a, provider: anthropic, model: m}]\ndelegate_to: [b]\n",
		"duplicate":        "models: [{name: a, provider: anthropic, model: m}, {name: a, provider: anthropic, model: m}]\n",
		"openai no url":    "models: [{name: a, provider: openai, model: m}]\n",
		"bad provider":     "models: [{name: a, provider: gemini, model: m}]\n",
		"bad effort":       "models: [{name: a, provider: anthropic, model: m, effort: huge}]\n",
		"old model key":    "model: claude-opus-5-5\n",
	} {
		if _, err := Load(writeConfig(t, body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEnvEmptyToolsEnabledDisablesAll(t *testing.T) {
	p := writeConfig(t, "tools:\n  enabled: [a]\n")
	t.Setenv("AGENT_TOOLS_ENABLED", "")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Tools.Enabled) != 0 {
		t.Errorf("tools enabled = %q", c.Tools.Enabled)
	}
}

func TestEnvInvalid(t *testing.T) {
	t.Setenv("AGENT_MAX_STEPS", "lots")
	if _, err := Load(""); err == nil {
		t.Error("bad number accepted")
	}
	t.Setenv("AGENT_MAX_STEPS", "")
	t.Setenv("AGENT_MAX_EVENTS", "10")
	if _, err := Load(""); err == nil {
		t.Error("max_events under 100 accepted")
	}
	t.Setenv("AGENT_MAX_EVENTS", "500")
	if c, err := Load(""); err != nil || c.MaxEvents != 500 {
		t.Errorf("AGENT_MAX_EVENTS=500: %v, %+v", err, c)
	}
	t.Setenv("AGENT_MAX_EVENTS", "")
	t.Setenv("AGENT_MODEL", "missing")
	if _, err := Load(""); err == nil {
		t.Error("unknown default model accepted")
	}
}

func TestPlugins(t *testing.T) {
	p := writeConfig(t, "plugins:\n  enabled: [{name: tcp, settings: {port: 9}}]\n")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Plugins.Enabled) != 1 || c.Plugins.Enabled[0].Settings["port"] != 9 {
		t.Errorf("plugins = %+v", c.Plugins)
	}
	if c.Plugins.Dir != filepath.Join(filepath.Dir(p), "plugins") {
		t.Errorf("plugins dir = %q", c.Plugins.Dir)
	}
}

func TestNames(t *testing.T) {
	host, _ := os.Hostname()
	c, err := Load(writeConfig(t, "name: Bob\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Bob" || c.Computer == "" || !strings.HasPrefix(host, c.Computer) {
		t.Errorf("name %q, computer %q", c.Name, c.Computer)
	}
	t.Setenv("AGENT_COMPUTER", "Mac Mini")
	if c, err = Load(writeConfig(t, "computer: other\n")); err != nil || c.Computer != "Mac Mini" {
		t.Errorf("computer from env: %v %v", c, err)
	}
	if _, err := Load(writeConfig(t, "name: \"a\\nb\"\n")); err == nil {
		t.Error("line break in a name accepted")
	}
}

func TestDefaultLocations(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "agent")
	if c.TokenFile != filepath.Join(dir, "tokens", "agent") || c.MemoryDir != filepath.Join(dir, "data", "memory") ||
		c.Commands.Dir != home || !c.Commands.Enabled {
		t.Errorf("token %s, memory %s, commands %+v", c.TokenFile, c.MemoryDir, c.Commands)
	}
	if _, err := Load(writeConfig(t, "name: ../x\n")); err == nil {
		t.Error("a name with a slash was accepted")
	}
}

func TestRulesFile(t *testing.T) {
	p := writeConfig(t, "")
	if c, err := Load(p); err != nil || c.Rules != "" {
		t.Errorf("no rules file: %v", err)
	}
	os.WriteFile(filepath.Join(filepath.Dir(p), "RULES.md"), []byte("Never read secrets.\n"), 0o644)
	if c, err := Load(p); err != nil || c.Rules != "Never read secrets." {
		t.Errorf("rules beside agent.yaml: %v %v", c, err)
	}
	if _, err := Load(writeConfig(t, "rules_file: missing.md\n")); err == nil {
		t.Error("missing rules_file accepted")
	}
}
