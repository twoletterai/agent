// Package session runs conversations with a model. A session owns its
// message history and an event log; clients send it Inputs at any time,
// including while it is working, and read its Events.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

// Agent holds what sessions share: the models, the tools and the settings.
type Agent struct {
	Models   *llm.Models
	Tools    *tools.Registry
	MaxSteps int // model calls per turn
	// MaxEvents is how many events a session keeps for clients to replay
	// (it holds up to twice this before compacting). 0 means 10000.
	MaxEvents int
	// System builds the system prompt. It is called once per session so
	// the prompt stays byte-identical across that session's requests.
	System func() string
}

// Input is a message from a client.
//
// Type "message" carries Text and a Mode:
//   - steer (default): handed to the model at its next checkpoint (after
//     the current model call or tool calls), without stopping its work.
//   - interrupt: stop the current work now, then handle this message.
//   - queue: handle after the current turn finishes, as its own turn.
//
// Model, if set, names one of the agent's configured models. The session
// uses it from the moment the message is handed to the model, and keeps
// using it until another message names a different one.
//
// Type "interrupt" stops the current work and carries no text.
type Input struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Text  string `json:"text,omitempty"`
	Mode  string `json:"mode,omitempty"`
	Model string `json:"model,omitempty"`
}

// Modes.
const (
	ModeSteer     = "steer"
	ModeInterrupt = "interrupt"
	ModeQueue     = "queue"
)

type pendingMsg struct {
	text  string
	mode  string
	model string
}

// Session is one conversation.
type Session struct {
	ID    string
	Log   *Log
	agent *Agent

	system string

	mu      sync.Mutex
	model   string // current model name
	running bool
	cancel  context.CancelFunc
	pending []pendingMsg // for the current or next turn
	queue   []pendingMsg // each becomes a later turn
	closed  bool

	saveErr atomic.Bool // a save error was reported

	// Touched only by the run goroutine (and by restore, before it starts).
	history []llm.Message

	files *files // nil when sessions are not saved

	wake chan struct{}
	stop chan struct{}
	done chan struct{}
}

// New creates an in-memory session using model (the agent's default if
// empty) and starts its worker.
func New(id string, a *Agent, model string) (*Session, error) {
	if model == "" {
		model = a.Models.Default()
	}
	if _, err := a.Models.Get(model); err != nil {
		return nil, err
	}
	s := newSession(id, a, model)
	go s.run()
	return s, nil
}

func (a *Agent) maxEvents() int {
	if a.MaxEvents > 0 {
		return a.MaxEvents
	}
	return 10000
}

func newSession(id string, a *Agent, model string) *Session {
	return &Session{
		ID:     id,
		Log:    NewLog(a.maxEvents()),
		agent:  a,
		system: a.System(),
		model:  model,
		wake:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
}

// attach saves the session through f from now on.
func (s *Session) attach(f *files) {
	s.files = f
	s.Log.mu.Lock()
	s.Log.saver = f
	s.Log.failed = s.saveFailed
	s.Log.mu.Unlock()
}

// saveFailed reports a write error once per session, so a full disk does
// not flood the log. The session carries on in memory.
func (s *Session) saveFailed(err error) {
	if s.saveErr.CompareAndSwap(false, true) {
		go s.emit(Event{Type: EvError, Text: "could not save this session to disk; it continues in memory only: " + err.Error()})
	}
}

// addMessage appends a message to the history and saves it.
func (s *Session) addMessage(m llm.Message) {
	s.history = append(s.history, m)
	if s.files != nil {
		if err := s.files.appendMessage(m); err != nil {
			s.saveFailed(err)
		}
	}
}

// extendLast adds blocks to the last message and saves them.
func (s *Session) extendLast(blocks []llm.Block) {
	last := &s.history[len(s.history)-1]
	last.Blocks = append(last.Blocks, blocks...)
	if s.files != nil {
		if err := s.files.extendLast(blocks); err != nil {
			s.saveFailed(err)
		}
	}
}

// Model returns the name of the model the session is using.
func (s *Session) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

// Close stops the session's worker and any running turn.
func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	close(s.stop)
	<-s.done
	if s.files != nil {
		s.files.close()
	}
}

// Submit hands a client input to the session. It never blocks on the
// model. The returned ack event is also written to the log.
func (s *Session) Submit(in Input) (Event, error) {
	if in.Model != "" {
		if _, err := s.agent.Models.Get(in.Model); err != nil {
			return Event{}, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Event{}, errors.New("session closed")
	}

	switch in.Type {
	case "interrupt":
		reason := "idle"
		if s.running && s.cancel != nil {
			s.cancel()
			reason = "interrupting"
		}
		return s.Log.Append(Event{Type: EvAck, ID: in.ID, Reason: reason}), nil

	case "message":
		if in.Text == "" {
			return Event{}, errors.New("message text is empty")
		}
		mode := in.Mode
		if mode == "" {
			mode = ModeSteer
		}
		msg := pendingMsg{text: in.Text, mode: mode, model: in.Model}
		var reason string
		switch {
		case !s.running:
			s.pending = append(s.pending, msg)
			reason = "starting"
		case mode == ModeSteer:
			s.pending = append(s.pending, msg)
			reason = "at_checkpoint"
		case mode == ModeInterrupt:
			s.pending = append(s.pending, msg)
			if s.cancel != nil {
				s.cancel()
			}
			reason = "interrupting"
		case mode == ModeQueue:
			s.queue = append(s.queue, msg)
			reason = "queued"
		default:
			return Event{}, fmt.Errorf("unknown mode %q (want steer, interrupt or queue)", mode)
		}
		select {
		case s.wake <- struct{}{}:
		default:
		}
		return s.Log.Append(Event{Type: EvAck, ID: in.ID, Reason: reason, Model: in.Model}), nil

	default:
		return Event{}, fmt.Errorf("unknown input type %q (want message or interrupt)", in.Type)
	}
}

func (s *Session) emit(e Event) { s.Log.Append(e) }

// run is the session's worker: it starts a turn whenever there is input.
func (s *Session) run() {
	defer close(s.done)
	for {
		select {
		case <-s.stop:
			return
		case <-s.wake:
		}
		for {
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}
			if len(s.pending) == 0 && len(s.queue) > 0 {
				s.pending, s.queue = s.queue[:1], s.queue[1:]
			}
			if len(s.pending) == 0 {
				s.running = false
				s.mu.Unlock()
				break
			}
			ctx, cancel := context.WithCancel(context.Background())
			s.running, s.cancel = true, cancel
			s.mu.Unlock()

			s.runTurn(ctx)
			cancel()

			s.mu.Lock()
			s.cancel = nil
			s.mu.Unlock()
		}
	}
}

// takePending removes the waiting messages and applies the last model any
// of them names.
func (s *Session) takePending() []pendingMsg {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending
	s.pending = nil
	for _, m := range p {
		if m.model != "" && m.model != s.model {
			s.model = m.model
			s.Log.Append(Event{Type: EvModel, Model: m.model})
			if s.files != nil {
				if err := s.files.setModel(m.model); err != nil {
					s.saveFailed(err)
				}
			}
		}
	}
	return p
}

// pendingBlocks turns user messages into text blocks. Messages that arrive
// while the model is mid-task are labelled so it knows they are new.
func pendingBlocks(msgs []pendingMsg, midTurn bool) []llm.Block {
	var out []llm.Block
	for _, m := range msgs {
		text := m.text
		switch {
		case m.mode == ModeInterrupt:
			text = "[The user interrupted your previous work with this message]\n" + text
		case midTurn:
			text = "[New message from the user, sent while you were working]\n" + text
		}
		out = append(out, llm.Block{Type: llm.BlockText, Text: text})
	}
	return out
}

// appendUser adds blocks as a user message, merging into the last message
// if it is already a user message (after an interrupted model call, or
// tool results from an interrupted turn), so roles keep alternating.
func (s *Session) appendUser(blocks []llm.Block) {
	if len(blocks) == 0 {
		return
	}
	if n := len(s.history); n > 0 && s.history[n-1].Role == llm.RoleUser {
		s.extendLast(blocks)
		return
	}
	s.addMessage(llm.Message{Role: llm.RoleUser, Blocks: blocks})
}

func (s *Session) request() llm.Request {
	req := llm.Request{System: s.system, Messages: s.history}
	for _, t := range s.agent.Tools.List() {
		sc := t.Schema()
		req.Tools = append(req.Tools, llm.ToolDef{
			Name: t.Name(), Description: t.Description(), Properties: sc.Properties, Required: sc.Required,
		})
	}
	return req
}

// runTurn drives the model until it stops calling tools, then checks for
// steering messages that arrived meanwhile.
func (s *Session) runTurn(ctx context.Context) {
	s.appendUser(pendingBlocks(s.takePending(), false))
	s.emit(Event{Type: EvTurnStart, Model: s.Model()})

	for step := 0; step < s.agent.MaxSteps; step++ {
		model, err := s.agent.Models.Get(s.Model())
		if err != nil {
			s.emit(Event{Type: EvError, Text: err.Error()})
			s.emit(Event{Type: EvTurnEnd, Reason: "error"})
			return
		}
		resp, err := model.Stream(ctx, s.request(), func(t string) {
			s.emit(Event{Type: EvTextDelta, Text: t})
		})
		if ctx.Err() != nil {
			// The partial response is dropped: history still ends with the
			// user message, and the next input merges into it.
			s.emit(Event{Type: EvTurnEnd, Reason: "interrupted"})
			return
		}
		if err != nil {
			s.emit(Event{Type: EvError, Text: err.Error()})
			s.emit(Event{Type: EvTurnEnd, Reason: "error"})
			return
		}
		if resp.StopReason == llm.StopRefusal {
			// A refusal can cut a tool call off mid-input: never run it,
			// and keep the response out of history.
			s.emit(Event{Type: EvError, Text: "the model declined this request (" + resp.Detail + ")"})
			s.emit(Event{Type: EvTurnEnd, Reason: "refusal"})
			return
		}
		s.addMessage(resp.Message)

		var results []llm.Block
		if uses := resp.ToolUses(); len(uses) > 0 {
			if resp.StopReason == llm.StopMaxTokens {
				// The last tool input was cut off. Answer every call so the
				// history stays valid, and let the model try again.
				for _, u := range uses {
					results = append(results, llm.Block{Type: llm.BlockToolResult, ToolUseID: u.ToolUseID, IsError: true,
						Text: "Not run: your response hit max_tokens before this tool input was complete. Call it again, with smaller inputs if needed."})
				}
			} else {
				results = s.runTools(ctx, uses)
			}
		}

		if ctx.Err() != nil {
			// Interrupted while tools ran: record their (cancelled) results
			// and stop. The interrupting message, if any, starts the next turn.
			s.appendUser(results)
			s.emit(Event{Type: EvTurnEnd, Reason: "interrupted"})
			return
		}

		// Checkpoint: hand over anything the user sent while we worked.
		steer := s.takePending()
		if len(steer) > 0 {
			s.emit(Event{Type: EvSteered, Text: fmt.Sprintf("%d message(s)", len(steer))})
		}
		if len(results) == 0 && len(steer) == 0 {
			s.emit(Event{Type: EvTurnEnd, Reason: "done"})
			return
		}
		// Tool results first, then the user's new text, in one user message.
		s.appendUser(append(results, pendingBlocks(steer, true)...))
	}
	s.emit(Event{Type: EvTurnEnd, Reason: "max_steps"})
}

// runTools runs one response's tool calls concurrently and returns their
// results in call order.
func (s *Session) runTools(ctx context.Context, uses []llm.Block) []llm.Block {
	results := make([]llm.Block, len(uses))
	var wg sync.WaitGroup
	for i, u := range uses {
		s.emit(Event{Type: EvToolCall, Name: u.ToolName, ToolUseID: u.ToolUseID, Input: u.Input})
		wg.Add(1)
		go func(i int, u llm.Block) {
			defer wg.Done()
			out, err := s.callTool(ctx, u.ToolName, u.Input)
			if ctx.Err() != nil {
				out, err = "", errors.New("interrupted by the user before this tool finished")
			}
			isErr := err != nil
			if isErr {
				out = err.Error()
			}
			s.emit(Event{Type: EvToolResult, Name: u.ToolName, ToolUseID: u.ToolUseID, Text: truncate(out, 2000), IsError: isErr})
			results[i] = llm.Block{Type: llm.BlockToolResult, ToolUseID: u.ToolUseID, Text: out, IsError: isErr}
		}(i, u)
	}
	wg.Wait()
	return results
}

func (s *Session) callTool(ctx context.Context, name string, input json.RawMessage) (string, error) {
	t, ok := s.agent.Tools.Get(name)
	if !ok {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	if err := tools.Validate(t.Schema(), input); err != nil {
		return "", fmt.Errorf("not run: %v. Raw input: %s", err, truncate(string(input), 500))
	}
	return t.Call(ctx, input)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
