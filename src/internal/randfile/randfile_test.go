package randfile

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLoadOrCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "token")
	first, created, err := LoadOrCreate(path, 32)
	if err != nil || !created || len(first) != 64 {
		t.Fatalf("%q %v %v", first, created, err)
	}
	if info, _ := os.Stat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if again, created, err := LoadOrCreate(path, 32); again != first || created || err != nil {
		t.Errorf("second load: %q %v %v", again, created, err)
	}
	os.WriteFile(path, []byte("\n"), 0o600)
	if _, _, err := LoadOrCreate(path, 32); err == nil {
		t.Error("empty file accepted")
	}
}
