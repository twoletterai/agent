package config

import (
	"os"
	"path/filepath"
	"reflect"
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
		"unknown default": "models: [{name: a, provider: anthropic, model: m}]\ndefault_model: b\n",
		"duplicate":       "models: [{name: a, provider: anthropic, model: m}, {name: a, provider: anthropic, model: m}]\n",
		"openai no url":   "models: [{name: a, provider: openai, model: m}]\n",
		"bad provider":    "models: [{name: a, provider: gemini, model: m}]\n",
		"bad effort":      "models: [{name: a, provider: anthropic, model: m, effort: huge}]\n",
		"old model key":   "model: claude-opus-5-5\n",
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

func TestEnvListenStillNeedsToken(t *testing.T) {
	t.Setenv("AGENT_LISTEN", "0.0.0.0:7700")
	t.Setenv("AGENT_TOKEN", "")
	if _, err := Load(""); err == nil {
		t.Error("public listen address accepted without a token")
	}
	t.Setenv("AGENT_TOKEN", "secret")
	if _, err := Load(""); err != nil {
		t.Error(err)
	}
}
