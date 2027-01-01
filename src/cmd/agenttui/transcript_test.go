package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func text(t *transcript) string { return ansi.Strip(strings.Join(t.lines(), "\n")) }

func TestTranscript(t *testing.T) {
	tr := &transcript{width: 40}
	for _, e := range []event{
		{Type: "ack", Text: "how full?", Reason: "starting"},
		{Type: "turn_start", Model: "local"},
		{Type: "tool_call", Name: "run_command", ToolUseID: "1", Input: json.RawMessage(`{"command":"df -h"}`)},
		{Type: "tool_call", Name: "read_file", ToolUseID: "2", Input: json.RawMessage(`{"path": "/x"}`)},
		{Type: "tool_result", Name: "read_file", ToolUseID: "2", Text: "no such file", IsError: true},
		{Type: "tool_result", Name: "run_command", ToolUseID: "1", Text: "1\n2\n3\n4\n5\n6\n7"},
		{Type: "text_delta", Text: "Half "},
		{Type: "text_delta", Text: "full."},
		{Type: "turn_end", Reason: "done"},
	} {
		tr.apply(e)
	}
	want := `> how full?

✓ $ df -h
  │ 1
  │ 2
  │ 3
  │ 4
  │ 5
  │ … 2 more lines (za)
✗ read_file {"path":"/x"}
  │ no such file

Half full.`
	if got := text(tr); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	tr.layout(40, true)
	if got := text(tr); !strings.Contains(got, "│ 7") {
		t.Errorf("open output is not whole:\n%s", got)
	}
}

// A file or a command's output on the agent's machine must not be able to
// control this terminal, even split over several events.
func TestTerminalCodesAreRemoved(t *testing.T) {
	tr := &transcript{width: 80}
	tr.apply(event{Type: "text_delta", Text: "a\x1b]52;c;"})
	tr.apply(event{Type: "text_delta", Text: "AAAA\x07b\x1b[2Jc\r\x9b31md\u202ee"})
	got := strings.Join(tr.lines(), "\n")
	if strings.ContainsAny(got, "\x1b\x07\r\u009b\u202e") || strings.Contains(got, "AAAA") {
		t.Errorf("terminal codes got through: %q", got)
	}
}
