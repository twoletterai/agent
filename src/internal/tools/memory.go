package tools

import (
	"context"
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

// Memory is the agent's own notes: a folder of Markdown files, with no
// subfolders.
type Memory struct {
	Dir string
}

// NewMemory creates the directory if needed.
func NewMemory(dir string) (*Memory, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Memory{Dir: dir}, nil
}

// path checks a memory file name and returns where the file is.
func (m *Memory) path(name string) (string, error) {
	if !memoryName.MatchString(name) {
		return "", fmt.Errorf("invalid memory file name %q: use a plain name ending in .md, like notes.md",
			name)
	}
	return filepath.Join(m.Dir, name), nil
}

// Index returns the contents of MEMORY.md, or "" if there is none.
func (m *Memory) Index() string {
	data, err := os.ReadFile(filepath.Join(m.Dir, IndexFile))
	if err != nil {
		return ""
	}
	const maxSize = 16 * 1024
	if len(data) > maxSize {
		return string(data[:maxSize]) + "\n[MEMORY.md truncated]"
	}
	return string(data)
}

// Tools returns the memory_list, memory_read and memory_write tools.
func (m *Memory) Tools() []Tool {
	return []Tool{
		newTool("memory_list",
			"List your memory files. Memory persists across sessions on this machine.",
			Schema{Properties: map[string]any{}},
			m.list),

		newTool("memory_read",
			"Read one of your memory files.",
			Schema{
				Properties: map[string]any{"name": stringField("File name, e.g. notes.md")},
				Required:   []string{"name"},
			},
			m.read),

		newTool("memory_write",
			"Create or overwrite one of your memory files. "+IndexFile+" is shown to you at the start "+
				"of every session: keep it short and use it to point at other files.",
			Schema{
				Properties: map[string]any{
					"name":    stringField("File name, e.g. notes.md"),
					"content": stringField("Full file contents"),
				},
				Required: []string{"name", "content"},
			},
			m.write),
	}
}

func (m *Memory) list(ctx context.Context, _ noInput) (string, error) {
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		return "", err
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && memoryName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		return "(no memory files yet)", nil
	}
	return strings.Join(names, "\n"), nil
}

type memoryReadInput struct {
	Name string `json:"name"`
}

func (m *Memory) read(ctx context.Context, in memoryReadInput) (string, error) {
	path, err := m.path(in.Name)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

type memoryWriteInput struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

func (m *Memory) write(ctx context.Context, in memoryWriteInput) (string, error) {
	path, err := m.path(in.Name)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(in.Content), 0o644); err != nil {
		return "", err
	}
	return "saved " + in.Name, nil
}
