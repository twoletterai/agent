package session

import (
	"context"
	"strings"
	"testing"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

// recorder is a fakeModel that also keeps the tools it was offered.
type recorder struct {
	fakeModel
	offered [][]string
}

func (r *recorder) Stream(ctx context.Context, req llm.Request, onText func(string)) (*llm.Response, error) {
	var names []string
	for _, def := range req.Tools {
		names = append(names, def.Name)
	}
	r.mu.Lock()
	r.offered = append(r.offered, names)
	r.mu.Unlock()
	return r.fakeModel.Stream(ctx, req, onText)
}

func delegateSession(t *testing.T, local, remote *recorder, ts ...tools.Tool) *Session {
	t.Helper()
	reg := tools.NewRegistry()
	reg.Add(ts...)
	agent := testAgent(reg,
		&llm.Model{ModelConfig: llm.ModelConfig{Name: "local"}, Provider: local},
		&llm.Model{ModelConfig: llm.ModelConfig{Name: "remote"}, Provider: remote})
	agent.DelegateTo = []string{"remote"}
	s, err := New("t", agent, "local")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func runToEnd(t *testing.T, s *Session, text string) []Event {
	t.Helper()
	_, live, cancel := s.Log.Subscribe(0)
	defer cancel()
	if _, err := s.Submit(Input{Type: InputMessage, Text: text}); err != nil {
		t.Fatal(err)
	}
	var events []Event
	for e := range live {
		events = append(events, e)
		if e.Type == EvTurnEnd {
			break
		}
	}
	return events
}

func TestDelegate(t *testing.T) {
	gate := &gateTool{started: make(chan struct{}, 1), release: make(chan struct{})}
	close(gate.release)
	local := &recorder{fakeModel: fakeModel{responses: []*llm.Response{
		toolMsg("d1", DelegateTool, `{"model":"remote","task":"solve it"}`), textMsg("done")}}}
	remote := &recorder{fakeModel: fakeModel{responses: []*llm.Response{
		toolMsg("g1", "gate", `{}`), textMsg("the answer is 42")}}}
	s := delegateSession(t, local, remote, gate)
	events := runToEnd(t, s, "private chat")

	// The remote model gets the task but not the conversation.
	if got := remote.request(0); !strings.Contains(got, "solve it") || strings.Contains(got, "private chat") {
		t.Errorf("remote was sent %s", got)
	}
	if got := local.request(1); !strings.Contains(got, "the answer is 42") || strings.Contains(got, "gate done") {
		t.Errorf("local got back %s", got)
	}
	// It has the same tools, but cannot delegate further.
	if got := strings.Join(local.offered[0], ","); got != "gate,"+DelegateTool {
		t.Errorf("local tools %s", got)
	}
	if got := strings.Join(remote.offered[0], ","); got != "gate" {
		t.Errorf("remote tools %s", got)
	}
	// Clients can tell whose tool calls are whose.
	models := map[string]string{}
	for _, e := range events {
		if e.Type == EvToolCall {
			models[e.Name] = e.Model
		}
	}
	if models["gate"] != "remote" || models[DelegateTool] != "" {
		t.Errorf("tool call models %v", models)
	}
	if s.Model() != "local" {
		t.Errorf("session switched to %s", s.Model())
	}
}

func TestDelegateRefusals(t *testing.T) {
	remote := &recorder{}
	local := &recorder{fakeModel: fakeModel{responses: []*llm.Response{
		toolMsg("1", DelegateTool, `{"model":"local","task":"x"}`),
		toolMsg("2", DelegateTool, `{"model":"remote","task":" "}`),
		toolMsg("3", DelegateTool, `{"model":"remote"}`),
		textMsg("ok")}}}
	events := runToEnd(t, delegateSession(t, local, remote), "go")
	failed := 0
	for _, e := range events {
		if e.Type == EvToolResult && e.IsError {
			failed++
		}
	}
	if failed != 3 || remote.count() != 0 {
		t.Errorf("%d refused, remote called %d times", failed, remote.count())
	}
}

func TestInterruptDelegated(t *testing.T) {
	remote := &recorder{} // no responses: works until cancelled
	local := &recorder{fakeModel: fakeModel{responses: []*llm.Response{
		toolMsg("1", DelegateTool, `{"model":"remote","task":"x"}`)}}}
	s := delegateSession(t, local, remote)
	_, live, cancel := s.Log.Subscribe(0)
	defer cancel()
	s.Submit(Input{Type: InputMessage, Text: "go"})
	for e := range live {
		if e.Type == EvToolCall {
			s.Submit(Input{Type: InputInterrupt})
		}
		if e.Type == EvTurnEnd {
			if e.Reason != EndInterrupted {
				t.Errorf("ended with %s", e.Reason)
			}
			return
		}
	}
}
