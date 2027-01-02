package plugin

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writePlugin(t *testing.T, name, manifest, script string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	os.MkdirAll(filepath.Join(dir, name), 0o755)
	os.WriteFile(filepath.Join(dir, name, "plugin.yaml"), []byte(manifest), 0o644)
	os.WriteFile(filepath.Join(dir, name, "run.sh"), []byte(script), 0o755)
	return dir
}

const manifest = "name: p\nkind: connection\nrun: {command: sh, args: [run.sh]}\n"

// The plugin gets its address and settings but not the agent's secrets, is
// restarted when it exits, and is asked to stop by closing its stdin.
func TestPluginLifecycle(t *testing.T) {
	t.Setenv("AGENT_TOKEN", "secret")
	dir := writePlugin(t, "p", manifest, `
echo "$AGENT_URL $PLUGIN_SETTINGS [$AGENT_TOKEN]" >> out
[ $(wc -l < out) = 1 ] && exit 1
cat
echo stopped >> out
`)
	p, err := Start(dir, Config{Name: "p", Settings: map[string]any{"port": 9}}, "ws://x", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	out := func() string {
		data, _ := os.ReadFile(filepath.Join(dir, "p", "out"))
		return string(data)
	}
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(out(), "\n") < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	p.Close()

	line := `ws://x {"port":9} []` + "\n"
	if got := out(); got != line+line+"stopped\n" {
		t.Errorf("got %q", got)
	}
}

func TestStartErrors(t *testing.T) {
	dir := writePlugin(t, "p", "name: p\nkind: mcp\nrun: {command: sh}\n", "")
	for _, name := range []string{"", "..", "../p", "missing", "p"} {
		if p, err := Start(dir, Config{Name: name}, "", slog.New(slog.DiscardHandler)); err == nil {
			p.Close()
			t.Errorf("%q: started", name)
		}
	}
}
