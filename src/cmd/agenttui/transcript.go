package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The terminal's own 16 colours, so its theme applies.
var (
	userStyle  = lipgloss.NewStyle().Foreground(lipgloss.Cyan).Bold(true)
	toolStyle  = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	errorStyle = lipgloss.NewStyle().Foreground(lipgloss.Red)
	dimStyle   = lipgloss.NewStyle().Faint(true)
	matchStyle = lipgloss.NewStyle().Reverse(true)
)

// foldedLines is how much of a tool's output shows while folded.
const foldedLines = 5

type kind int

const (
	kindUser kind = iota
	kindAnswer
	kindTool
	kindNote
	kindError
)

// entry is one block of the transcript.
type entry struct {
	kind   kind
	text   string
	label  string // user: what happens to the message
	id     string // tool: the call's id
	result string // tool
	done   bool   // tool
	failed bool   // tool

	lines []string // rendered; nil when out of date
}

// transcript is a session's events as text.
type transcript struct {
	entries []*entry
	width   int
	open    bool // show tools' whole output
}

func (t *transcript) add(e *entry) { t.entries = append(t.entries, e) }

// apply adds an event.
func (t *transcript) apply(e event) {
	switch e.Type {
	case "ack":
		if e.Text == "" {
			return // an interrupt; turn_end follows
		}
		label := map[string]string{
			"at_checkpoint": "read at the next checkpoint", "interrupting": "interrupts", "queued": "queued",
		}[e.Reason]
		t.add(&entry{kind: kindUser, text: e.Text, label: label})
	case "text_delta":
		if n := len(t.entries); n > 0 && t.entries[n-1].kind == kindAnswer {
			last := t.entries[n-1]
			last.text += e.Text
			last.lines = nil
			return
		}
		t.add(&entry{kind: kindAnswer, text: e.Text})
	case "tool_call":
		text := describeCall(e.Name, e.Input)
		if e.Model != "" {
			text = e.Model + ": " + text
		}
		t.add(&entry{kind: kindTool, id: e.ToolUseID, text: text})
	case "tool_result":
		for i := len(t.entries) - 1; i >= 0; i-- {
			if call := t.entries[i]; call.kind == kindTool && call.id == e.ToolUseID && !call.done {
				call.result, call.done, call.failed, call.lines = e.Text, true, e.IsError, nil
				return
			}
		}
		t.add(&entry{kind: kindTool, text: e.Name, result: e.Text, done: true, failed: e.IsError})
	case "model":
		t.add(&entry{kind: kindNote, text: strings.TrimSpace("now using " + e.Model + " " + e.Text)})
	case "compacted":
		t.add(&entry{kind: kindNote, text: "older messages were summarised to make room"})
	case "error":
		t.add(&entry{kind: kindError, text: e.Text})
	case "turn_end":
		if e.Reason != "done" {
			t.add(&entry{kind: kindNote, text: "stopped: " + e.Reason})
		}
	}
}

// describeCall shows a command as a command, and other tools with their input.
func describeCall(name string, input json.RawMessage) string {
	if name == "run_command" {
		var in struct{ Command, Dir string }
		if json.Unmarshal(input, &in) == nil && in.Command != "" {
			if in.Dir != "" {
				return in.Dir + " $ " + in.Command
			}
			return "$ " + in.Command
		}
	}
	var compact bytes.Buffer
	if json.Compact(&compact, input) != nil {
		return name
	}
	return name + " " + compact.String()
}

// layout sets the width and whether tool output is open.
func (t *transcript) layout(width int, open bool) {
	if width == t.width && open == t.open {
		return
	}
	t.width, t.open = width, open
	for _, e := range t.entries {
		e.lines = nil
	}
}

// lines is the whole transcript, wrapped to the width.
func (t *transcript) lines() []string {
	var out []string
	for i, e := range t.entries {
		if e.lines == nil {
			e.lines = t.render(e)
		}
		// Calls in a row stay together.
		if i > 0 && !(e.kind == kindTool && t.entries[i-1].kind == kindTool) {
			out = append(out, "")
		}
		out = append(out, e.lines...)
	}
	return out
}

func (t *transcript) render(e *entry) []string {
	switch e.kind {
	case kindUser:
		lines := styled(userStyle, wrap(e.text, t.width-2), "> ", "  ")
		if e.label != "" {
			lines = append(lines, dimStyle.Render("  ("+e.label+")"))
		}
		return lines
	case kindTool:
		mark, style := "… ", toolStyle
		if e.done {
			mark = "✓ "
		}
		if e.failed {
			mark, style = "✗ ", errorStyle
		}
		call := wrap(e.text, t.width-2)
		if !t.open && len(call) > foldedLines {
			call = append(call[:foldedLines:foldedLines], "…")
		}
		lines := styled(style, call, mark, "  ")
		if text := strings.TrimSpace(e.result); text != "" {
			result := wrap(text, t.width-4)
			if hidden := len(result) - foldedLines; !t.open && hidden > 0 {
				result = append(result[:foldedLines:foldedLines], fmt.Sprintf("… %d more lines (za)", hidden))
			}
			lines = append(lines, styled(dimStyle, result, "  │ ", "  │ ")...)
		}
		return lines
	case kindNote:
		return styled(dimStyle, wrap(e.text, t.width-2), "· ", "  ")
	case kindError:
		return styled(errorStyle, wrap(e.text, t.width-2), "! ", "  ")
	}
	return wrap(strings.Trim(e.text, "\n"), t.width)
}

func styled(style lipgloss.Style, lines []string, first, rest string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		prefix := rest
		if i == 0 {
			prefix = first
		}
		out[i] = style.Render(prefix + line)
	}
	return out
}

func wrap(text string, width int) []string {
	return strings.Split(ansi.Wrap(clean(text), max(width, 1), ""), "\n")
}

// clean takes out everything a terminal would act on. Text from the agent can
// hold whatever was in a file or a command's output there, and must not be
// able to move the cursor, retitle the window or write to the clipboard here.
func clean(text string) string {
	text = strings.ReplaceAll(ansi.Strip(text), "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return -1
		}
		return r
	}, text)
}

// cleanLine is clean for text that must stay on one line.
func cleanLine(text string) string {
	return strings.Join(strings.Fields(clean(text)), " ")
}
