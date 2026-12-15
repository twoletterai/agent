package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// IndexFile is the memory file loaded into the system prompt of every new
// session. The agent keeps it short and points to other memory files.
const IndexFile = "MEMORY.md"

var memoryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}\.md$`)

// Memory is the agent's own notes directory: flat Markdown files.
type Memory struct{ Dir string }

// NewMemory creates the directory if needed.
func NewMemory(dir string) (*Memory, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Memory{Dir: dir}, nil
}

func (m *Memory) path(name string) (string, error) {
	if !memoryName.MatchString(name) {
		return "", fmt.Errorf("invalid memory file name %q: use a plain name ending in .md, like notes.md", name)
	}
	return filepath.Join(m.Dir, name), nil
}

// Index returns the contents of MEMORY.md, or "" if there is none.
func (m *Memory) Index() string {
	b, err := os.ReadFile(filepath.Join(m.Dir, IndexFile))
	if err != nil {
		return ""
	}
	const max = 16 * 1024
	if len(b) > max {
		return string(b[:max]) + "\n[MEMORY.md truncated]"
	}
	return string(b)
}

// Tools returns memory_list, memory_read and memory_write.
func (m *Memory) Tools() []Tool {
	return []Tool{
		&funcTool{
			name:   "memory_list",
			desc:   "List your memory files. Memory persists across sessions on this machine.",
			schema: Schema{Properties: map[string]any{}},
			fn: func(ctx context.Context, in json.RawMessage) (string, error) {
				entries, err := os.ReadDir(m.Dir)
				if err != nil {
					return "", err
				}
				var names []string
				for _, e := range entries {
					if !e.IsDir() && memoryName.MatchString(e.Name()) {
						names = append(names, e.Name())
					}
				}
				if len(names) == 0 {
					return "(no memory files yet)", nil
				}
				return strings.Join(names, "\n"), nil
			},
		},
		&funcTool{
			name:   "memory_read",
			desc:   "Read one of your memory files.",
			schema: Schema{Properties: map[string]any{"name": str("File name, e.g. notes.md")}, Required: []string{"name"}},
			fn: func(ctx context.Context, in json.RawMessage) (string, error) {
				var a struct {
					Name string `json:"name"`
				}
				if err := decodeStrict(in, &a); err != nil {
					return "", err
				}
				p, err := m.path(a.Name)
				if err != nil {
					return "", err
				}
				b, err := os.ReadFile(p)
				if err != nil {
					return "", err
				}
				return string(b), nil
			},
		},
		&funcTool{
			name: "memory_write",
			desc: "Create or overwrite one of your memory files. " + IndexFile + " is shown to you at the start of every session: keep it short and use it to point at other files.",
			schema: Schema{Properties: map[string]any{
				"name":    str("File name, e.g. notes.md"),
				"content": str("Full file contents"),
			}, Required: []string{"name", "content"}},
			fn: func(ctx context.Context, in json.RawMessage) (string, error) {
				var a struct {
					Name    string `json:"name"`
					Content string `json:"content"`
				}
				if err := decodeStrict(in, &a); err != nil {
					return "", err
				}
				p, err := m.path(a.Name)
				if err != nil {
					return "", err
				}
				if err := os.WriteFile(p, []byte(a.Content), 0o644); err != nil {
					return "", err
				}
				return "saved " + a.Name, nil
			},
		},
	}
}
