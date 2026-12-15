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
model: from-file
effort: low
max_steps: 5
tools:
  dir: tools
  enabled: [a, b]
`)
	t.Setenv("AGENT_MODEL", "from-env")
	t.Setenv("AGENT_EFFORT", "max")
	t.Setenv("AGENT_MAX_TOKENS", "1234")
	t.Setenv("AGENT_TOOLS_ENABLED", " hostinfo , s3 ,")
	t.Setenv("AGENT_MEMORY_DIR", "/var/lib/agent/memory")

	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "from-env" || c.Effort != "max" || c.MaxTokens != 1234 {
		t.Errorf("got model=%q effort=%q max_tokens=%d", c.Model, c.Effort, c.MaxTokens)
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
	t.Setenv("AGENT_EFFORT", "extreme")
	if _, err := Load(""); err == nil {
		t.Error("bad effort accepted")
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
