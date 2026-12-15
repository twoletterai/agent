package session

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/twoletterai/agent/src/internal/tools"
)

// fakeModel replays scripted responses and records each request's messages.
type fakeModel struct {
	mu        sync.Mutex
	responses []string // BetaMessage JSON
	requests  [][]byte // marshalled Messages of each request
	block     chan struct{}
}

func (f *fakeModel) Stream(ctx context.Context, p anthropic.BetaMessageNewParams, onText func(string)) (*anthropic.BetaMessage, error) {
	b, _ := json.Marshal(p.Messages)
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
	var m anthropic.BetaMessage
	if err := json.Unmarshal([]byte(r), &m); err != nil {
		return nil, err
	}
	onText("x")
	return &m, nil
}

func (f *fakeModel) request(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.requests[i])
}

func textMsg(t string) string {
	return `{"id":"m","type":"message","role":"assistant","model":"x","stop_reason":"end_turn","content":[{"type":"text","text":"` + t + `"}],"usage":{}}`
}

func toolMsg(id, name, input string) string {
	return `{"id":"m","type":"message","role":"assistant","model":"x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":` + input + `}],"usage":{}}`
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

func newTestSession(t *testing.T, m *fakeModel, ts ...tools.Tool) *Session {
	reg := tools.NewRegistry()
	reg.Add(ts...)
	s := New("t", &Agent{Model: m, Tools: reg, Config: Config{Model: "x", Effort: "high", MaxTokens: 1000, MaxSteps: 10}, System: func() string { return "sys" }})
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
	m := &fakeModel{responses: []string{toolMsg("t1", "gate", `{}`), textMsg("ok")}}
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
	m := &fakeModel{responses: []string{toolMsg("t1", "gate", `{}`), textMsg("switched")}}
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
	m.responses = []string{textMsg("ok")}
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
	m := &fakeModel{responses: []string{toolMsg("t1", "gate", `{}`), textMsg("one"), textMsg("two")}}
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
	deadline := time.After(2 * time.Second)
	for {
		m.mu.Lock()
		n := len(m.requests)
		m.mu.Unlock()
		if n == 3 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("queued turn never ran")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if !strings.Contains(m.request(2), "later") {
		t.Fatal("queued message not sent in its own turn")
	}
}

func TestInvalidToolInputIsNotRun(t *testing.T) {
	called := false
	reg := tools.NewRegistry()
	m := &fakeModel{responses: []string{toolMsg("t1", "needs_path", `{}`), textMsg("ok")}}
	reg.Add(&stubTool{schema: tools.Schema{Required: []string{"path"}}, fn: func() { called = true }})
	s := New("t", &Agent{Model: m, Tools: reg, Config: Config{Model: "x", MaxTokens: 1000, MaxSteps: 10}, System: func() string { return "" }})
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
	// Older than retained: returns what is kept.
	if got := l.Since(0); len(got) != 3 || got[0].Seq != 3 {
		t.Fatalf("Since(0) = %+v", got)
	}
	backlog, ch, cancel := l.Subscribe(4)
	defer cancel()
	l.Append(Event{Type: "y"})
	if len(backlog) != 1 || (<-ch).Seq != 6 {
		t.Fatal("subscribe gap or overlap")
	}
}
