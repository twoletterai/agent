package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/twoletterai/agent/src/internal/config"
	"github.com/twoletterai/agent/src/internal/tools"
)

const basePrompt = `You are an agent running on the machine %q (%s/%s). People and programs send you requests over a connection; your text replies are streamed back to them.

New messages can arrive while you work. They appear in your input marked as new; take them into account before continuing, and change course if they ask you to.

You have your own memory directory, which persists between sessions. Save what you learn about this machine, its data and how to reach its backends, so later sessions start from it.`

// systemPrompt builds the system prompt of a new session from these
// parts, in order:
//
//  1. who the agent is and how it works (basePrompt);
//  2. the file paths it may use;
//  3. each tool package's instructions;
//  4. the configured system_prompt;
//  5. the memory index, MEMORY.md.
func systemPrompt(cfg *config.Config, ts *toolset) string {
	host, _ := os.Hostname()
	parts := []string{fmt.Sprintf(basePrompt, host, runtime.GOOS, runtime.GOARCH)}

	if ts.files != nil {
		parts = append(parts, describePaths(ts.files))
	}

	for _, pkg := range ts.packages {
		if pkg.InstructionsText != "" {
			parts = append(parts, fmt.Sprintf("<tool_package name=%q>\n%s\n</tool_package>",
				pkg.Name, strings.TrimSpace(pkg.InstructionsText)))
		}
	}

	if cfg.SystemPrompt != "" {
		parts = append(parts, strings.TrimSpace(cfg.SystemPrompt))
	}

	if index := ts.memory.Index(); index != "" {
		parts = append(parts, fmt.Sprintf("<memory file=%q>\n%s\n</memory>",
			tools.IndexFile, strings.TrimSpace(index)))
	}

	return strings.Join(parts, "\n\n")
}

func describePaths(files *tools.FS) string {
	var b strings.Builder
	b.WriteString("You can access these paths with the file tools:")
	for _, root := range files.Roots() {
		access := "read-only"
		if root.Write {
			access = "read-write"
		}
		fmt.Fprintf(&b, "\n- %s (%s)", root.Path, access)
	}
	return b.String()
}
