package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/twoletterai/agent/src/internal/llm"
)

// searchStore holds two sessions: "old", and "new", which was used last.
func searchStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	agentSays := func(blocks ...llm.Block) llm.Message {
		return llm.Message{Role: llm.RoleAssistant, Blocks: blocks}
	}
	use := func(id, name, input string) llm.Block {
		return llm.Block{Type: llm.BlockToolUse, ToolUseID: id, ToolName: name, Input: json.RawMessage(input)}
	}
	result := func(id, text string) llm.Block {
		return llm.Block{Type: llm.BlockToolResult, ToolUseID: id, Text: text}
	}

	d, err := store.create("old", "m")
	if err != nil {
		t.Fatal(err)
	}
	d.appendMessage(userText("the Blue\n  Heron server is slow"))
	d.appendMessage(agentSays(use("t1", "run_command", `{"command":"grep \"a<b\" \\\n  && echo blue heron"}`)))
	d.appendMessage(llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{result("t1", strings.Repeat("é", 1000)+"blue heron"+strings.Repeat("z", 1000))}})
	d.extendLastMessage([]llm.Block{{Type: llm.BlockText, Text: "added later"}})
	d.replaceHistory([]llm.Message{userText(summaryPrefix + "blue heron")})
	d.close()

	d, err = store.create("new", "m")
	if err != nil {
		t.Fatal(err)
	}
	d.appendMessage(userText("hello"))
	d.appendMessage(agentSays(use("s1", SearchTool, `{"text":"blue heron"}`)))
	d.appendMessage(llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{result("s1", "blue heron")}})
	d.appendMessage(agentSays(llm.Block{Type: llm.BlockText, Text: "It was BLUE HERON."}))
	d.close()

	past := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(store.dir, "old", "history.jsonl"), past, past)

	// The line being written, and a damaged one.
	f, _ := openForAppend(filepath.Join(store.dir, "new", "history.jsonl"))
	f.WriteString("{damaged}\n" + `{"append":{"role":"user","blocks":[{"type":"text","text":"blue heron`)
	f.Close()
	return store
}

func TestSearch(t *testing.T) {
	store := searchStore(t)
	ctx := context.Background()

	matches, more, err := store.Search(ctx, Query{Text: " blue heron "})
	if err != nil || more {
		t.Fatal(more, err)
	}
	type found struct {
		session string
		line    int
		from    string
		tool    string
	}
	want := []found{
		{"new", 4, FromAgent, ""},
		{"old", 3, FromToolResult, "run_command"},
		{"old", 2, FromToolCall, "run_command"},
		{"old", 1, FromUser, ""},
	}
	if len(matches) != len(want) {
		t.Fatalf("got %+v", matches)
	}
	for i, m := range matches {
		if got := (found{m.Session, m.Line, m.From, m.Tool}); got != want[i] {
			t.Errorf("match %d: got %+v, want %+v", i, got, want[i])
		}
	}
	if text := matches[1].Text; len(text) > 700 || !strings.HasPrefix(text, "…é") || !strings.HasSuffix(text, "z…") {
		t.Errorf("snippet %q", text)
	}

	// JSON's escapes do not get in the way, and nothing is a pattern.
	for text, line := range map[string]int{`grep "a<b" \ &&`: 2, "ADDED later": 4, "blue.heron": 0} {
		got, _, err := store.Search(ctx, Query{Text: text})
		if err != nil || (line == 0) != (len(got) == 0) || (line > 0 && got[0].Line != line) {
			t.Errorf("%q: %+v, %v", text, got, err)
		}
	}

	got, more, _ := store.Search(ctx, Query{Text: "blue heron", Session: "old", Limit: 2})
	if len(got) != 2 || !more || got[0].Session != "old" {
		t.Errorf("limited: %+v, more %v", got, more)
	}
	if _, _, err := store.Search(ctx, Query{Text: "x", Session: "../old"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown session: %v", err)
	}
	for _, q := range []Query{{Text: " "}, {Text: "x", Limit: -1}, {Text: "x", Limit: maxMatches + 1}} {
		if _, _, err := store.Search(ctx, q); !errors.Is(err, ErrBadQuery) {
			t.Errorf("%+v: %v", q, err)
		}
	}
}

// The model finds what was said in another session.
func TestSearchTool(t *testing.T) {
	store := searchStore(t)
	m := &smallModel{t: t, realLimit: 1 << 20}
	m.reply = func(n int) *llm.Response {
		if n == 1 {
			return toolMsg("c", SearchTool, `{"text":"blue heron","session":"old"}`)
		}
		return textMsg("found it")
	}
	_, s := smallSession(t, m, 100_000, store, NewSearchTool(store))
	runToEnd(t, s, "what was slow?")
	text := m.last[2].Blocks[0].Text
	for _, want := range []string{"[session old, line 1, user]", "[session old, line 2, tool_call run_command]", store.dir} {
		if !strings.Contains(text, want) {
			t.Errorf("result lacks %q: %s", want, text)
		}
	}
}
