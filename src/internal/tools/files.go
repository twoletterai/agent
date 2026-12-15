package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Root is a directory the agent may access.
type Root struct {
	Path  string `yaml:"path"`
	Write bool   `yaml:"write"`
}

// FS enforces the file allowlist. Every path is resolved through symlinks
// and must land inside a root; writes need a root with Write set.
type FS struct {
	roots   []Root // resolved, absolute
	maxRead int64
}

// NewFS resolves the roots. Each root must exist and be a directory.
func NewFS(roots []Root, maxRead int64) (*FS, error) {
	f := &FS{maxRead: maxRead}
	for _, r := range roots {
		abs, err := filepath.Abs(r.Path)
		if err != nil {
			return nil, err
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("file root %s: %w", r.Path, err)
		}
		if st, err := os.Stat(real); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("file root %s is not a directory", r.Path)
		}
		f.roots = append(f.roots, Root{Path: real, Write: r.Write})
	}
	return f, nil
}

// Roots returns the resolved roots.
func (f *FS) Roots() []Root { return f.roots }

// Resolve returns the real path for p, or an error if p is outside every
// root (or, for write, outside every writable root). p may not exist yet; in
// that case its nearest existing ancestor is resolved.
func (f *FS) Resolve(p string, write bool) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path must be absolute: %s", p)
	}
	p = filepath.Clean(p)

	// Resolve the longest existing prefix through symlinks, then re-append
	// the parts that do not exist yet.
	existing, rest := p, ""
	for {
		real, err := filepath.EvalSymlinks(existing)
		if err == nil {
			existing = filepath.Join(real, rest)
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("no such path: %s", p)
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}

	for _, r := range f.roots {
		if within(r.Path, existing) {
			if write && !r.Write {
				return "", fmt.Errorf("permission denied: %s is read-only", r.Path)
			}
			return existing, nil
		}
	}
	return "", fmt.Errorf("permission denied: %s is outside the allowed paths", p)
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// FileTools returns list_files, read_file and write_file bound to f.
func FileTools(f *FS) []Tool {
	var desc strings.Builder
	desc.WriteString("Allowed paths:")
	for _, r := range f.roots {
		mode := "read-only"
		if r.Write {
			mode = "read-write"
		}
		fmt.Fprintf(&desc, "\n- %s (%s)", r.Path, mode)
	}
	allowed := desc.String()

	return []Tool{
		&funcTool{
			name:   "list_files",
			desc:   "List a directory on this machine. Paths must be absolute.\n" + allowed,
			schema: Schema{Properties: map[string]any{"path": str("Absolute directory path")}, Required: []string{"path"}},
			fn: func(ctx context.Context, in json.RawMessage) (string, error) {
				var a struct {
					Path string `json:"path"`
				}
				if err := decodeStrict(in, &a); err != nil {
					return "", err
				}
				p, err := f.Resolve(a.Path, false)
				if err != nil {
					return "", err
				}
				entries, err := os.ReadDir(p)
				if err != nil {
					return "", err
				}
				var b strings.Builder
				for _, e := range entries {
					if e.IsDir() {
						fmt.Fprintf(&b, "%s/\n", e.Name())
						continue
					}
					size := int64(-1)
					if info, err := e.Info(); err == nil {
						size = info.Size()
					}
					fmt.Fprintf(&b, "%s\t%d bytes\n", e.Name(), size)
				}
				if b.Len() == 0 {
					return "(empty directory)", nil
				}
				return b.String(), nil
			},
		},
		&funcTool{
			name: "read_file",
			desc: fmt.Sprintf("Read a text file on this machine. Returns at most %d bytes per call; use offset to read further. Paths must be absolute.\n%s", f.maxRead, allowed),
			schema: Schema{Properties: map[string]any{
				"path":   str("Absolute file path"),
				"offset": intg("Byte offset to start reading from (default 0)"),
			}, Required: []string{"path"}},
			fn: func(ctx context.Context, in json.RawMessage) (string, error) {
				var a struct {
					Path   string `json:"path"`
					Offset int64  `json:"offset"`
				}
				if err := decodeStrict(in, &a); err != nil {
					return "", err
				}
				p, err := f.Resolve(a.Path, false)
				if err != nil {
					return "", err
				}
				file, err := os.Open(p)
				if err != nil {
					return "", err
				}
				defer file.Close()
				st, err := file.Stat()
				if err != nil {
					return "", err
				}
				if st.IsDir() {
					return "", fmt.Errorf("%s is a directory; use list_files", a.Path)
				}
				if _, err := file.Seek(a.Offset, io.SeekStart); err != nil {
					return "", err
				}
				buf := make([]byte, f.maxRead)
				n, err := io.ReadFull(file, buf)
				if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
					return "", err
				}
				out := string(buf[:n])
				if end := a.Offset + int64(n); end < st.Size() {
					out += fmt.Sprintf("\n[truncated: read bytes %d-%d of %d; call again with offset=%d]", a.Offset, end, st.Size(), end)
				}
				return out, nil
			},
		},
		&funcTool{
			name: "write_file",
			desc: "Create or overwrite a text file on this machine. Parent directories are created. Paths must be absolute.\n" + allowed,
			schema: Schema{Properties: map[string]any{
				"path":    str("Absolute file path"),
				"content": str("Full file contents"),
			}, Required: []string{"path", "content"}},
			fn: func(ctx context.Context, in json.RawMessage) (string, error) {
				var a struct {
					Path    string `json:"path"`
					Content string `json:"content"`
				}
				if err := decodeStrict(in, &a); err != nil {
					return "", err
				}
				p, err := f.Resolve(a.Path, true)
				if err != nil {
					return "", err
				}
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					return "", err
				}
				if err := os.WriteFile(p, []byte(a.Content), 0o644); err != nil {
					return "", err
				}
				return fmt.Sprintf("wrote %d bytes to %s", len(a.Content), a.Path), nil
			},
		},
	}
}
