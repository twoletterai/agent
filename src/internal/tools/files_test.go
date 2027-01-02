package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFSAllowlist(t *testing.T) {
	base := t.TempDir()
	ro := filepath.Join(base, "ro")
	rw := filepath.Join(base, "rw")
	secret := filepath.Join(base, "secret")
	for _, d := range []string{ro, rw, secret} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(filepath.Join(secret, "key"), []byte("hunter2"), 0o600)
	os.WriteFile(filepath.Join(ro, "a.txt"), []byte("hello"), 0o644)
	// A symlink inside an allowed root that points outside it.
	os.Symlink(secret, filepath.Join(ro, "escape"))

	f, err := NewFS([]Root{{Path: ro}, {Path: rw, Write: true}}, 1024)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		path  string
		write bool
		ok    bool
	}{
		{filepath.Join(ro, "a.txt"), false, true},
		{filepath.Join(ro, "a.txt"), true, false},                 // read-only root
		{filepath.Join(ro, "..", "secret", "key"), false, false},  // .. escape
		{filepath.Join(ro, "escape", "key"), false, false},        // symlink escape
		{filepath.Join(rw, "new", "dir", "file.txt"), true, true}, // new nested file
		{"relative/path", false, false},
		{secret, false, false},
	}
	for _, c := range cases {
		_, err := f.Resolve(c.path, c.write)
		if (err == nil) != c.ok {
			t.Errorf("Resolve(%q, write=%v): err=%v, want ok=%v", c.path, c.write, err, c.ok)
		}
	}
}

func TestReadFileTruncates(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Repeat("x", 100)), 0o644)
	f, _ := NewFS([]Root{{Path: dir}}, 10)
	var read Tool
	for _, tl := range FileTools(f) {
		if tl.Name() == "read_file" {
			read = tl
		}
	}
	in, _ := json.Marshal(map[string]any{"path": filepath.Join(f.Roots()[0].Path, "big.txt")})
	out, err := read.Call(context.Background(), in)
	if err != nil || !strings.Contains(out, "offset=10") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestValidate(t *testing.T) {
	s := Schema{Required: []string{"path"}}
	if err := Validate(s, json.RawMessage(`{"path":"/x"}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{}`, `{"path":"/x"`, `[1]`, `{"path":1} {}`} {
		if Validate(s, json.RawMessage(bad)) == nil {
			t.Errorf("Validate(%s) passed", bad)
		}
	}
}

func TestEditBlockAndProtect(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		os.WriteFile(path, []byte(text), 0o755)
		return path
	}
	script, env, own := write("run.sh", "one two two"), write(".env", "k=v"), write("RULES.md", "be good")
	os.Symlink(own, filepath.Join(dir, "alias"))

	f, _ := NewFS([]Root{{Path: dir, Write: true}}, 1024)
	if err := f.Block([]string{`/\.env$`}); err != nil {
		t.Fatal(err)
	}
	f.Protect(own, "")

	edit := func(path, old, new string) error {
		_, err := f.editFile(context.Background(), editFileInput{Path: path, OldText: old, NewText: new})
		return err
	}
	if err := edit(script, "one", "1"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(script)
	info, _ := os.Stat(script)
	if string(data) != "1 two two" || runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Errorf("after edit: %q %v", data, info.Mode())
	}
	for _, old := range []string{"two", "missing", ""} {
		if edit(script, old, "x") == nil {
			t.Errorf("edit of %q accepted", old)
		}
	}
	for _, path := range []string{env, own, filepath.Join(dir, "alias")} {
		if _, err := f.Resolve(path, false); err == nil {
			t.Errorf("%s can be read", path)
		}
	}
}
