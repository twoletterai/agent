package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

// smallModel has a small context. It answers with reply, writes a fixed
// summary when asked for one, and refuses requests that do not fit.
type smallModel struct {
	t         *testing.T
	realLimit int // bytes of messages it really accepts
	reply     func(n int) *llm.Response
	calls     int
	summaries []string // the prompts it was given to summarise
	last      []llm.Message
}

func (m *smallModel) Stream(_ context.Context, req llm.Request, _ func(string)) (*llm.Response, error) {
	raw, _ := json.Marshal(req.Messages)
	if len(raw) > m.realLimit {
		return nil, errors.New("HTTP 400: request exceeds the available context size")
	}
	if req.System == summarySystem {
		m.summaries = append(m.summaries, req.Messages[0].Blocks[0].Text)
		return textMsg("SUMMARY"), nil
	}
	checkValid(m.t, req.Messages)
	m.last = req.Messages
	m.calls++
	return m.reply(m.calls), nil
}

// checkValid fails if a provider would reject the messages.
func checkValid(t *testing.T, msgs []llm.Message) {
	t.Helper()
	calls := map[string]bool{}
	for i, m := range msgs {
		if want := []string{llm.RoleUser, llm.RoleAssistant}[i%2]; m.Role != want {
			t.Errorf("message %d has role %s", i, m.Role)
		}
		if len(m.Blocks) == 0 {
			t.Errorf("message %d is empty", i)
		}
		results := 0
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolResult {
				results++
				if !calls[b.ToolUseID] {
					t.Errorf("result for unknown call %s", b.ToolUseID)
				}
			}
		}
		if i > 0 && results != len(calls) {
			t.Errorf("message %d has %d results for %d calls", i, results, len(calls))
		}
		calls = map[string]bool{}
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolUse {
				calls[b.ToolUseID] = true
			}
		}
	}
}

type bigTool struct{ bytes int }

func (bigTool) Name() string         { return "big" }
func (bigTool) Description() string  { return "test" }
func (bigTool) Schema() tools.Schema { return tools.Schema{Properties: map[string]any{}} }
func (b bigTool) Call(context.Context, json.RawMessage) (string, error) {
	return "START" + strings.Repeat("x", b.bytes) + "END", nil
}

func smallSession(t *testing.T, m *smallModel, contextTokens int, store *Store, ts ...tools.Tool) (*Hub, *Session) {
	t.Helper()
	reg := tools.NewRegistry()
	reg.Add(ts...)
	agent := testAgent(reg, &llm.Model{
		ModelConfig: llm.ModelConfig{Name: "small", ContextTokens: contextTokens, MaxTokens: 1000}, Provider: m})
	agent.MaxSteps = 100
	hub := NewHub(agent, store)
	s, err := hub.Get("s", true, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)
	return hub, s
}

func countType(events []Event, kind string) int {
	n := 0
	for _, e := range events {
		if e.Type == kind {
			n++
		}
	}
	return n
}

// One long turn full of tool calls outgrows the context several times.
func TestLongTurnIsSummarised(t *testing.T) {
	m := &smallModel{t: t, realLimit: 60_000}
	m.reply = func(n int) *llm.Response {
		if n == 40 {
			return textMsg("finished")
		}
		r := toolMsg(fmt.Sprintf("c%d", n), "big", `{}`)
		r.Message.Blocks = append([]llm.Block{{Type: llm.BlockOpaque, Provider: "anthropic",
			Raw: json.RawMessage(`{"n":` + fmt.Sprint(n) + `}`)}}, r.Message.Blocks...)
		return r
	}
	store, _ := OpenStore(t.TempDir())
	hub, s := smallSession(t, m, 10_000, store, bigTool{3000})
	events := runToEnd(t, s, "please fix the ORIGINAL REQUEST")

	if end := events[len(events)-1]; end.Reason != EndDone || countType(events, EvError) > 0 {
		t.Fatalf("ended with %+v", end)
	}
	if countType(events, EvCompacted) < 2 {
		t.Errorf("summarised %d times", countType(events, EvCompacted))
	}
	first := m.last[0].Blocks
	if !strings.Contains(first[0].Text, "SUMMARY") || first[1].Text != "please fix the ORIGINAL REQUEST" || len(first) != 2 {
		t.Errorf("first message %+v", first)
	}
	if !strings.Contains(m.summaries[1], "SUMMARY") {
		t.Error("the second summary was not given the first")
	}

	// What is on disk is the shortened history, and it loads.
	want, _ := json.Marshal(withoutOpaque(s.history))
	hub.Close()
	hub2 := NewHub(hub.agent, store)
	defer hub2.Close()
	if n, errs := hub2.Restore(); n != 1 || len(errs) > 0 {
		t.Fatal(n, errs)
	}
	s2, _ := hub2.Get("s", false, "")
	got, _ := json.Marshal(s2.history)
	if string(got) != string(want) {
		t.Errorf("restored %d bytes, want %d", len(got), len(want))
	}
	if strings.Contains(string(got), llm.BlockOpaque) {
		t.Error("opaque blocks survived a restart")
	}
}

// Many short turns: the newest message is kept word for word.
func TestManyTurnsAreSummarised(t *testing.T) {
	m := &smallModel{t: t, realLimit: 60_000, reply: func(int) *llm.Response { return textMsg(strings.Repeat("y", 2000)) }}
	_, s := smallSession(t, m, 10_000, nil)
	compacted := 0
	for i := range 30 {
		text := fmt.Sprintf("question %d", i)
		events := runToEnd(t, s, text)
		compacted += countType(events, EvCompacted)
		blocks := m.last[len(m.last)-1].Blocks
		if blocks[len(blocks)-1].Text != text {
			t.Fatalf("turn %d: last block %.80q", i, blocks[len(blocks)-1].Text)
		}
	}
	if compacted == 0 {
		t.Error("never summarised")
	}
}

// The configured context is larger than the real one, so only the
// server's error reveals that the request is too long.
func TestTooLongErrorSummarises(t *testing.T) {
	m := &smallModel{t: t, realLimit: 9_000, reply: func(int) *llm.Response { return textMsg(strings.Repeat("y", 1000)) }}
	_, s := smallSession(t, m, 1_000_000, nil)
	compacted := 0
	for range 20 {
		events := runToEnd(t, s, "again")
		compacted += countType(events, EvCompacted)
		if countType(events, EvError) > 0 {
			t.Fatalf("%+v", events)
		}
	}
	if compacted == 0 {
		t.Error("never summarised")
	}
}

func TestNothingToSummariseGivesTheError(t *testing.T) {
	m := &smallModel{t: t, realLimit: 1000}
	_, s := smallSession(t, m, 10_000, nil)
	events := runToEnd(t, s, strings.Repeat("z", 50_000))
	if events[len(events)-1].Reason != EndError || countType(events, EvCompacted) > 0 {
		t.Errorf("%+v", events[len(events)-1])
	}
}

func TestLongToolOutputIsShortened(t *testing.T) {
	m := &smallModel{t: t, realLimit: 1 << 30}
	m.reply = func(n int) *llm.Response {
		if n == 1 {
			return toolMsg("c", "big", `{}`)
		}
		return textMsg("ok")
	}
	_, s := smallSession(t, m, 10_000, nil, bigTool{100_000})
	runToEnd(t, s, "go")
	text := m.last[2].Blocks[0].Text
	if len(text) > 5200 || !strings.HasPrefix(text, "START") || !strings.HasSuffix(text, "END") {
		t.Errorf("%d bytes", len(text))
	}
}
