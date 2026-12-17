package session

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

// fakeModel replays scripted responses and records each request's messages.
type fakeModel struct {
	mu        sync.Mutex
	responses []*llm.Response
	requests  [][]byte // marshalled Messages of each request
}

func (f *fakeModel) Stream(ctx context.Context, req llm.Request, onText func(string)) (*llm.Response, error) {
	b, _ := json.Marshal(req.Messages)
	f.mu.Lock()
	f.requests = append(f.requests, b)
	if len(f.responses) == 0 {
		f.mu.Unlock()
		// Block until cancelled: simulates a long generation.
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r := f.responses[0]
	f.responses = f.responses[1:]
	f.mu.Unlock()
	onText("x")
	return r, nil
}

func (f *fakeModel) request(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.requests[i])
}

func (f *fakeModel) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func textMsg(t string) *llm.Response {
	return &llm.Response{StopReason: llm.StopEnd, Message: llm.Message{Role: llm.RoleAssistant,
		Blocks: []llm.Block{{Type: llm.BlockText, Text: t}}}}
}

func toolMsg(id, name, input string) *llm.Response {
	return &llm.Response{StopReason: llm.StopToolUse, Message: llm.Message{Role: llm.RoleAssistant,
		Blocks: []llm.Block{{Type: llm.BlockToolUse, ToolUseID: id, ToolName: name, Input: json.RawMessage(input)}}}}
}

// gateTool blocks until released or cancelled.
type gateTool struct {
	started chan struct{}
	release chan struct{}
}

func (g *gateTool) Name() string         { return "gate" }
func (g *gateTool) Description() string  { return "test" }
func (g *gateTool) Schema() tools.Schema { return tools.Schema{Properties: map[string]any{}} }
func (g *gateTool) Call(ctx context.Context, _ json.RawMessage) (string, error) {
	g.started <- struct{}{}
	select {
	case <-g.release:
		return "gate done", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func testAgent(reg *tools.Registry, models ...*llm.Model) *Agent {
	return &Agent{Models: llm.NewModelsFrom(models[0].Name, models...), Tools: reg, MaxSteps: 10, System: func() string { return "sys" }}
}

func newTestSession(t *testing.T, m *fakeModel, ts ...tools.Tool) *Session {
	reg := tools.NewRegistry()
	reg.Add(ts...)
	s, err := New("t", testAgent(reg, &llm.Model{ModelConfig: llm.ModelConfig{Name: "fake"}, Provider: m}), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func waitFor(t *testing.T, s *Session, typ, reason string) Event {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		for _, e := range s.Log.Since(0) {
			if e.Type == typ && (reason == "" || e.Reason == reason) {
				return e
			}
		}
		select {
		case <-deadline:
			t.Fatalf("no %s/%s event; log: %+v", typ, reason, s.Log.Since(0))
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestSteerArrivesAtCheckpoint(t *testing.T) {
	gate := &gateTool{started: make(chan struct{}), release: make(chan struct{})}
	m := &fakeModel{responses: []*llm.Response{toolMsg("t1", "gate", `{}`), textMsg("ok")}}
	s := newTestSession(t, m, gate)

	s.Submit(Input{Type: "message", Text: "do the thing"})
	<-gate.started
	ack, _ := s.Submit(Input{Type: "message", Text: "also check X", ID: "c2"})
	if ack.Reason != "at_checkpoint" {
		t.Fatalf("ack reason %q", ack.Reason)
	}
	close(gate.release)
	waitFor(t, s, EvTurnEnd, "done")

	// The second request carries the tool result and the steering text in
	// the same user message.
	req := m.request(1)
	if !strings.Contains(req, "gate done") || !strings.Contains(req, "also check X") {
		t.Fatalf("second request missing tool result or steer: %s", req)
	}
	var msgs []map[string]any
	json.Unmarshal([]byte(req), &msgs)
	if len(msgs) != 3 {
		t.Fatalf("want user, assistant, user; got %d messages", len(msgs))
	}
}

func TestInterruptDuringToolStartsNewTurn(t *testing.T) {
	gate := &gateTool{started: make(chan struct{}), release: make(chan struct{})}
	m := &fakeModel{responses: []*llm.Response{toolMsg("t1", "gate", `{}`), textMsg("switched")}}
	s := newTestSession(t, m, gate)

	s.Submit(Input{Type: "message", Text: "long job"})
	<-gate.started
	s.Submit(Input{Type: "message", Text: "stop, do Y instead", Mode: ModeInterrupt})
	waitFor(t, s, EvTurnEnd, "interrupted")
	waitFor(t, s, EvTurnEnd, "done")

	req := m.request(1)
	if !strings.Contains(req, "interrupted by the user") || !strings.Contains(req, "do Y instead") {
		t.Fatalf("second request: %s", req)
	}
}

func TestInterruptDuringGenerationDropsPartial(t *testing.T) {
	m := &fakeModel{} // no responses: the model call blocks until cancelled
	s := newTestSession(t, m)

	s.Submit(Input{Type: "message", Text: "first"})
	waitFor(t, s, EvTurnStart, "")
	s.Submit(Input{Type: "interrupt"})
	waitFor(t, s, EvTurnEnd, "interrupted")

	m.mu.Lock()
	m.responses = []*llm.Response{textMsg("ok")}
	m.mu.Unlock()
	s.Submit(Input{Type: "message", Text: "second"})
	waitFor(t, s, EvTurnEnd, "done")

	// "first" was never answered, so "second" merges into the same user
	// message rather than producing two user messages in a row.
	var msgs []map[string]any
	json.Unmarshal([]byte(m.request(1)), &msgs)
	if len(msgs) != 1 {
		t.Fatalf("want 1 merged user message, got %d: %s", len(msgs), m.request(1))
	}
}

func TestQueueWaitsForTurn(t *testing.T) {
	gate := &gateTool{started: make(chan struct{}), release: make(chan struct{})}
	m := &fakeModel{responses: []*llm.Response{toolMsg("t1", "gate", `{}`), textMsg("one"), textMsg("two")}}
	s := newTestSession(t, m, gate)

	s.Submit(Input{Type: "message", Text: "first"})
	<-gate.started
	ack, _ := s.Submit(Input{Type: "message", Text: "later", Mode: ModeQueue})
	if ack.Reason != "queued" {
		t.Fatalf("ack %q", ack.Reason)
	}
	close(gate.release)
	waitFor(t, s, EvTurnEnd, "done")
	// The queued message must not appear in the first turn's second call.
	if strings.Contains(m.request(1), "later") {
		t.Fatal("queued message leaked into the running turn")
	}
	waitRequests(t, m, 3)
	if !strings.Contains(m.request(2), "later") {
		t.Fatal("queued message not sent in its own turn")
	}
}

func TestInvalidToolInputIsNotRun(t *testing.T) {
	called := false
	reg := tools.NewRegistry()
	m := &fakeModel{responses: []*llm.Response{toolMsg("t1", "needs_path", `{}`), textMsg("ok")}}
	reg.Add(&stubTool{schema: tools.Schema{Required: []string{"path"}}, fn: func() { called = true }})
	s, _ := New("t", testAgent(reg, &llm.Model{ModelConfig: llm.ModelConfig{Name: "fake"}, Provider: m}), "")
	defer s.Close()
	s.Submit(Input{Type: "message", Text: "go"})
	waitFor(t, s, EvTurnEnd, "done")
	if called {
		t.Fatal("tool ran with invalid input")
	}
	if !strings.Contains(m.request(1), "missing required field") {
		t.Fatalf("model not told why: %s", m.request(1))
	}
}

type stubTool struct {
	schema tools.Schema
	fn     func()
}

func (s *stubTool) Name() string         { return "needs_path" }
func (s *stubTool) Description() string  { return "" }
func (s *stubTool) Schema() tools.Schema { return s.schema }
func (s *stubTool) Call(context.Context, json.RawMessage) (string, error) {
	s.fn()
	return "", nil
}

func TestLogResume(t *testing.T) {
	l := NewLog(3)
	for i := 0; i < 5; i++ {
		l.Append(Event{Type: "x"})
	}
	got := l.Since(3)
	if len(got) != 2 || got[0].Seq != 4 {
		t.Fatalf("Since(3) = %+v", got)
	}
	// Under 2*max nothing is dropped yet.
	if got := l.Since(0); len(got) != 5 || got[0].Seq != 1 {
		t.Fatalf("Since(0) = %+v", got)
	}
	backlog, ch, cancel := l.Subscribe(4)
	defer cancel()
	l.Append(Event{Type: "y"})
	if len(backlog) != 1 || (<-ch).Seq != 6 {
		t.Fatal("subscribe gap or overlap")
	}
}

func waitRequests(t *testing.T, m *fakeModel, n int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for m.count() < n {
		select {
		case <-deadline:
			t.Fatalf("model got %d requests, want %d", m.count(), n)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestModelChoice(t *testing.T) {
	gate := &gateTool{started: make(chan struct{}), release: make(chan struct{})}
	big := &fakeModel{responses: []*llm.Response{toolMsg("t1", "gate", `{}`)}}
	small := &fakeModel{responses: []*llm.Response{textMsg("from small"), textMsg("again")}}
	reg := tools.NewRegistry()
	reg.Add(gate)
	a := testAgent(reg,
		&llm.Model{ModelConfig: llm.ModelConfig{Name: "big"}, Provider: big},
		&llm.Model{ModelConfig: llm.ModelConfig{Name: "small"}, Provider: small})

	if _, err := New("x", a, "nope"); err == nil {
		t.Fatal("unknown model accepted at creation")
	}
	s, _ := New("t", a, "")
	defer s.Close()
	if s.Model() != "big" {
		t.Fatalf("default model %q", s.Model())
	}
	if _, err := s.Submit(Input{Type: "message", Text: "hi", Model: "nope"}); err == nil {
		t.Fatal("unknown model accepted in a message")
	}

	// A steer message naming another model switches at the checkpoint: the
	// tool call's follow-up goes to "small".
	s.Submit(Input{Type: "message", Text: "start"})
	<-gate.started
	s.Submit(Input{Type: "message", Text: "finish on the small model", Model: "small"})
	close(gate.release)
	waitFor(t, s, EvTurnEnd, "done")
	if big.count() != 1 || small.count() != 1 {
		t.Fatalf("big got %d requests, small got %d", big.count(), small.count())
	}
	if !strings.Contains(small.request(0), "gate done") {
		t.Fatal("small model did not get the conversation so far")
	}
	waitFor(t, s, EvModel, "")

	// The choice sticks for later messages.
	s.Submit(Input{Type: "message", Text: "next"})
	waitRequests(t, small, 2)
	if s.Model() != "small" {
		t.Fatalf("model %q after switch", s.Model())
	}
}

func TestUnknownModeRejectedWhenIdle(t *testing.T) {
	s := newTestSession(t, &fakeModel{})
	if _, err := s.Submit(Input{Type: InputMessage, Text: "hi", Mode: "bogus"}); err == nil {
		t.Fatal("unknown mode accepted")
	}
}
