package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	block   []*regexp.Regexp
	protect []string // resolved, absolute
	maxRead int64
}

// NewFS resolves the roots. Each root must exist and be a directory.
func NewFS(roots []Root, maxRead int64) (*FS, error) {
	f := &FS{maxRead: maxRead}
	for _, root := range roots {
		abs, err := filepath.Abs(root.Path)
		if err != nil {
			return nil, err
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("file root %s: %w", root.Path, err)
		}
		if info, err := os.Stat(real); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("file root %s is not a directory", root.Path)
		}
		f.roots = append(f.roots, Root{Path: real, Write: root.Write})
	}
	return f, nil
}

// Block refuses files whose real path matches one of these regular
// expressions, even inside a root. On Windows, / in a pattern matches \ too.
func (f *FS) Block(patterns []string) error {
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return fmt.Errorf("block_files pattern %q: %w", pattern, err)
		}
		f.block = append(f.block, re)
	}
	return nil
}

// Protect refuses these files, even inside a root. It is for the agent's
// own settings and token.
func (f *FS) Protect(paths ...string) {
	for _, path := range paths {
		if path == "" {
			continue
		}
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		if real, err := resolveSymlinks(path); err == nil {
			path = real
		}
		f.protect = append(f.protect, path)
	}
}

// Roots returns the resolved roots.
func (f *FS) Roots() []Root {
	return f.roots
}

// Resolve checks that path is allowed and returns its real location, with
// symlinks followed. It is an error if the real location is outside every
// root, or, when write is set, outside every writable root.
//
// The path may not exist yet (a file about to be written). Then its
// nearest existing parent is resolved, and the missing part added back.
func (f *FS) Resolve(path string, write bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path must be absolute: %s", path)
	}
	real, err := resolveSymlinks(filepath.Clean(path))
	if err != nil {
		return "", err
	}

	if slices.Contains(f.protect, real) {
		return "", fmt.Errorf("permission denied: %s belongs to the agent's own setup", path)
	}
	for _, re := range f.block {
		if re.MatchString(real) || re.MatchString(filepath.ToSlash(real)) {
			return "", fmt.Errorf("permission denied: the owner blocks files matching %q", re)
		}
	}
	for _, root := range f.roots {
		if !isWithin(root.Path, real) {
			continue
		}
		if write && !root.Write {
			return "", fmt.Errorf("permission denied: %s is read-only", root.Path)
		}
		return real, nil
	}
	return "", fmt.Errorf("permission denied: %s is outside the allowed paths", path)
}

// resolveSymlinks is filepath.EvalSymlinks for a path that may not exist.
// It walks up to the nearest parent that exists, resolves that, and adds
// the missing part back.
func resolveSymlinks(path string) (string, error) {
	existing := path
	missing := ""
	for {
		real, err := filepath.EvalSymlinks(existing)
		if err == nil {
			return filepath.Join(real, missing), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("no such path: %s", path)
		}
		missing = filepath.Join(filepath.Base(existing), missing)
		existing = parent
	}
}

// isWithin reports whether path is root or inside it.
func isWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// FileTools returns the list_files, read_file, edit_file and write_file tools, which
// can only reach the paths f allows.
func FileTools(f *FS) []Tool {
	allowed := f.describeRoots()
	return []Tool{
		newTool("list_files",
			"List a directory on this machine. Paths must be absolute.\n"+allowed,
			Schema{
				Properties: map[string]any{"path": stringField("Absolute directory path")},
				Required:   []string{"path"},
			},
			f.listFiles),

		newTool("read_file",
			fmt.Sprintf("Read a text file on this machine. Returns at most %d bytes per call; "+
				"use offset to read further. Paths must be absolute.\n%s", f.maxRead, allowed),
			Schema{
				Properties: map[string]any{
					"path":   stringField("Absolute file path"),
					"offset": integerField("Byte offset to start reading from (default 0)"),
				},
				Required: []string{"path"},
			},
			f.readFile),

		newTool("edit_file",
			"Change part of a text file: replaces old_text, which must occur exactly once, with new_text. "+
				"Prefer this to write_file for a file that exists. Paths must be absolute.\n"+allowed,
			Schema{
				Properties: map[string]any{
					"path":     stringField("Absolute file path"),
					"old_text": stringField("The exact text to replace, with enough around it to be unique"),
					"new_text": stringField("What to put in its place"),
				},
				Required: []string{"path", "old_text", "new_text"},
			},
			f.editFile),

		newTool("write_file",
			"Create or overwrite a text file on this machine. Parent directories are created. "+
				"Paths must be absolute.\n"+allowed,
			Schema{
				Properties: map[string]any{
					"path":    stringField("Absolute file path"),
					"content": stringField("Full file contents"),
				},
				Required: []string{"path", "content"},
			},
			f.writeFile),
	}
}

// describeRoots lists the allowed paths, for the tool descriptions.
func (f *FS) describeRoots() string {
	var b strings.Builder
	b.WriteString("Allowed paths:")
	for _, root := range f.roots {
		access := "read-only"
		if root.Write {
			access = "read-write"
		}
		fmt.Fprintf(&b, "\n- %s (%s)", root.Path, access)
	}
	return b.String()
}

type listFilesInput struct {
	Path string `json:"path"`
}

func (f *FS) listFiles(ctx context.Context, in listFilesInput) (string, error) {
	dir, err := f.Resolve(in.Path, false)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "(empty directory)", nil
	}

	var out strings.Builder
	for _, entry := range entries {
		if entry.IsDir() {
			fmt.Fprintf(&out, "%s/\n", entry.Name())
			continue
		}
		size := int64(-1) // unknown
		if info, err := entry.Info(); err == nil {
			size = info.Size()
		}
		fmt.Fprintf(&out, "%s\t%d bytes\n", entry.Name(), size)
	}
	return out.String(), nil
}

type readFileInput struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
}

// readFile returns up to f.maxRead bytes from in.Offset. If there is more,
// it says so and where to continue.
func (f *FS) readFile(ctx context.Context, in readFileInput) (string, error) {
	path, err := f.Resolve(in.Path, false)
	if err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory; use list_files", in.Path)
	}
	if _, err := file.Seek(in.Offset, io.SeekStart); err != nil {
		return "", err
	}

	buf := make([]byte, f.maxRead)
	n, err := io.ReadFull(file, buf)
	reachedEnd := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
	if err != nil && !reachedEnd {
		return "", err
	}

	out := string(buf[:n])
	end := in.Offset + int64(n)
	if end < info.Size() {
		out += fmt.Sprintf("\n[truncated: read bytes %d-%d of %d; call again with offset=%d]",
			in.Offset, end, info.Size(), end)
	}
	return out, nil
}

type editFileInput struct {
	Path    string `json:"path"`
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

func (f *FS) editFile(ctx context.Context, in editFileInput) (string, error) {
	path, err := f.Resolve(in.Path, true)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text := string(data)
	if in.OldText == "" {
		return "", errors.New("old_text is empty")
	}
	if n := strings.Count(text, in.OldText); n != 1 {
		return "", fmt.Errorf("old_text occurs %d times in %s; it must occur exactly once", n, in.Path)
	}
	text = strings.Replace(text, in.OldText, in.NewText, 1)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil { // keeps the file's mode
		return "", err
	}
	return "edited " + in.Path, nil
}

type writeFileInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (f *FS) writeFile(ctx context.Context, in writeFileInput) (string, error) {
	path, err := f.Resolve(in.Path, true)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(in.Content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(in.Content), in.Path), nil
}
