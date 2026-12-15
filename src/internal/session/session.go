// Package session runs conversations with the model. A session owns its
// message history and an event log; clients send it Inputs at any time,
// including while it is working, and read its Events.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/twoletterai/agent/src/internal/tools"
)

// Model streams one model response. onText receives text as it arrives.
// When ctx is cancelled it must return promptly.
type Model interface {
	Stream(ctx context.Context, params anthropic.BetaMessageNewParams, onText func(string)) (*anthropic.BetaMessage, error)
}

// Config is what every session shares.
type Config struct {
	Model     string
	Effort    string
	MaxTokens int64
	MaxSteps  int // model calls per turn
}

// Agent holds what sessions share: the model, the tools and the settings.
type Agent struct {
	Model  Model
	Tools  *tools.Registry
	Config Config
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
// Type "interrupt" stops the current work and carries no text.
type Input struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	Text string `json:"text,omitempty"`
	Mode string `json:"mode,omitempty"`
}

// Modes.
const (
	ModeSteer     = "steer"
	ModeInterrupt = "interrupt"
	ModeQueue     = "queue"
)

type pendingMsg struct {
	text string
	mode string
}

// Session is one conversation.
type Session struct {
	ID    string
	Log   *Log
	agent *Agent

	system string

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	pending []pendingMsg // for the current or next turn
	queue   []pendingMsg // each becomes a later turn
	closed  bool

	// Touched only by the run goroutine.
	history []anthropic.BetaMessageParam

	wake chan struct{}
	stop chan struct{}
	done chan struct{}
}

// New creates a session and starts its worker.
func New(id string, a *Agent) *Session {
	s := &Session{
		ID:     id,
		Log:    NewLog(10000),
		agent:  a,
		system: a.System(),
		wake:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go s.run()
	return s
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
}

// Submit hands a client input to the session. It never blocks on the
// model. The returned ack event is also written to the log.
func (s *Session) Submit(in Input) (Event, error) {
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
		msg := pendingMsg{text: in.Text, mode: mode}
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
		return s.Log.Append(Event{Type: EvAck, ID: in.ID, Reason: reason}), nil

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

func (s *Session) drainPending() []pendingMsg {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending
	s.pending = nil
	return p
}

// pendingBlocks turns user messages into text blocks. Messages that arrive
// while the model is mid-task are labelled so it knows they are new.
func pendingBlocks(msgs []pendingMsg, midTurn bool) []anthropic.BetaContentBlockParamUnion {
	var out []anthropic.BetaContentBlockParamUnion
	for _, m := range msgs {
		text := m.text
		switch {
		case m.mode == ModeInterrupt:
			text = "[The user interrupted your previous work with this message]\n" + text
		case midTurn:
			text = "[New message from the user, sent while you were working]\n" + text
		}
		out = append(out, anthropic.NewBetaTextBlock(text))
	}
	return out
}

// appendUser adds blocks as a user message, merging into the last message
// if it is already a user message (after an interrupted model call, or
// tool results from an interrupted turn), so roles keep alternating.
func (s *Session) appendUser(blocks []anthropic.BetaContentBlockParamUnion) {
	if len(blocks) == 0 {
		return
	}
	if n := len(s.history); n > 0 && s.history[n-1].OfUser != nil {
		u := s.history[n-1].OfUser
		u.Content = append(u.Content, blocks...)
		return
	}
	s.history = append(s.history, anthropic.NewBetaUserMessage(blocks...))
}

func (s *Session) params() anthropic.BetaMessageNewParams {
	cfg := s.agent.Config
	var toolParams []anthropic.BetaToolUnionParam
	for _, t := range s.agent.Tools.List() {
		sc := t.Schema()
		tp := anthropic.BetaToolParam{
			Name:        t.Name(),
			Description: anthropic.String(t.Description()),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: sc.Properties, Required: sc.Required},
			// Large inputs (file contents) stream as they are generated;
			// runTools validates every input before running it.
			EagerInputStreaming: anthropic.Bool(true),
		}
		toolParams = append(toolParams, anthropic.BetaToolUnionParam{OfTool: &tp})
	}
	p := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(cfg.Model),
		MaxTokens: cfg.MaxTokens,
		Messages:  s.history,
		Tools:     toolParams,
		System:    []anthropic.BetaTextBlockParam{{Text: s.system}},
		// Cache the growing conversation prefix automatically.
		CacheControl: anthropic.BetaCacheControlEphemeralParam{},
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(cfg.Effort)},
		// If the model declines on policy grounds, let the API re-serve the
		// request on a fallback model it picks by refusal category.
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
	return p
}

// runTurn drives the model until it stops calling tools, then checks for
// steering messages that arrived meanwhile.
func (s *Session) runTurn(ctx context.Context) {
	s.appendUser(pendingBlocks(s.drainPending(), false))
	s.emit(Event{Type: EvTurnStart})

	for step := 0; step < s.agent.Config.MaxSteps; step++ {
		msg, err := s.agent.Model.Stream(ctx, s.params(), func(t string) {
			s.emit(Event{Type: EvTextDelta, Text: t})
		})
		if ctx.Err() != nil {
			// The partial response is dropped: history still ends with the
			// user message, and the next input merges into it.
			s.emit(Event{Type: EvTurnEnd, Reason: "interrupted"})
			return
		}
		if err != nil {
			s.emit(Event{Type: EvError, Text: describeError(err)})
			s.emit(Event{Type: EvTurnEnd, Reason: "error"})
			return
		}
		if msg.StopReason == anthropic.BetaStopReasonRefusal {
			// A refusal can cut a tool call off mid-input: never run it,
			// and keep the response out of history.
			s.emit(Event{Type: EvError, Text: "the model declined this request (" + string(msg.StopDetails.Category) + ")"})
			s.emit(Event{Type: EvTurnEnd, Reason: "refusal"})
			return
		}
		s.history = append(s.history, msg.ToParam())

		var uses []anthropic.BetaToolUseBlock
		for _, b := range msg.Content {
			if u, ok := b.AsAny().(anthropic.BetaToolUseBlock); ok {
				uses = append(uses, u)
			}
		}

		var results []anthropic.BetaContentBlockParamUnion
		if len(uses) > 0 {
			if msg.StopReason == anthropic.BetaStopReasonMaxTokens {
				// The last tool input was cut off. Answer every call so the
				// history stays valid, and let the model try again.
				for _, u := range uses {
					results = append(results, anthropic.NewBetaToolResultBlock(u.ID,
						"Not run: your response hit max_tokens before this tool input was complete. Call it again, with smaller inputs if needed.", true))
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
		steer := s.drainPending()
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
func (s *Session) runTools(ctx context.Context, uses []anthropic.BetaToolUseBlock) []anthropic.BetaContentBlockParamUnion {
	results := make([]anthropic.BetaContentBlockParamUnion, len(uses))
	var wg sync.WaitGroup
	for i, u := range uses {
		input := json.RawMessage(u.JSON.Input.Raw())
		s.emit(Event{Type: EvToolCall, Name: u.Name, ToolUseID: u.ID, Input: input})
		wg.Add(1)
		go func(i int, u anthropic.BetaToolUseBlock) {
			defer wg.Done()
			out, err := s.callTool(ctx, u.Name, input)
			if ctx.Err() != nil {
				out, err = "", errors.New("interrupted by the user before this tool finished")
			}
			isErr := err != nil
			if isErr {
				out = err.Error()
			}
			s.emit(Event{Type: EvToolResult, Name: u.Name, ToolUseID: u.ID, Text: truncate(out, 2000), IsError: isErr})
			results[i] = anthropic.NewBetaToolResultBlock(u.ID, out, isErr)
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

func describeError(err error) string {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case 401, 403:
			return "Claude API authentication failed: check ANTHROPIC_API_KEY (" + apiErr.Error() + ")"
		case 429:
			return "Claude API rate limit reached; try again shortly"
		default:
			return fmt.Sprintf("Claude API error %d: %v", apiErr.StatusCode, apiErr)
		}
	}
	return err.Error()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
