package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

// Reasons a turn ends, sent as the Reason of the turn_end event.
const (
	EndDone        = "done"        // the model finished and nothing new arrived
	EndInterrupted = "interrupted" // a client interrupted
	EndError       = "error"       // the model call failed
	EndRefusal     = "refusal"     // the model declined
	EndMaxSteps    = "max_steps"   // the turn hit Agent.MaxSteps
	EndRestarted   = "restarted"   // the agent restarted in the middle of the turn
)

// work is the session's worker goroutine. It sleeps until there is input,
// then runs turns until nothing is left.
func (s *Session) work() {
	defer close(s.done)
	for {
		select {
		case <-s.stop:
			return
		case <-s.wake:
		}
		for {
			ctx, ok := s.startTurn()
			if !ok {
				break
			}
			s.runTurn(ctx)
			s.finishTurn()
		}
	}
}

// startTurn checks for input and, if there is some, marks the session as
// working and returns a context that cancels the turn. Waiting messages go
// first; if there are none, the oldest queued message gets its own turn.
func (s *Session) startTurn() (context.Context, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, false
	}
	if len(s.waiting) == 0 && len(s.queued) > 0 {
		s.waiting = []userMessage{s.queued[0]}
		s.queued = s.queued[1:]
	}
	if len(s.waiting) == 0 {
		s.working = false
		return nil, false
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.working = true
	s.cancel = cancel
	return ctx, true
}

func (s *Session) finishTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel()
	s.cancel = nil
}

// runTurn hands the waiting messages to the model and works until the turn
// ends.
func (s *Session) runTurn(ctx context.Context) {
	s.addUserMessages(s.takeWaiting(), false)
	s.emit(Event{Type: EvTurnStart, Model: s.Model()})

	for range s.agent.MaxSteps {
		if reason := s.step(ctx); reason != "" {
			s.emit(Event{Type: EvTurnEnd, Reason: reason})
			return
		}
	}
	s.emit(Event{Type: EvTurnEnd, Reason: EndMaxSteps})
}

// step is one round of a turn:
//
//  1. call the model;
//  2. run the tools it asked for;
//  3. the checkpoint: hand over messages the user sent meanwhile.
//
// It returns why the turn ends, or "" if the turn goes on.
func (s *Session) step(ctx context.Context) (endReason string) {
	from := caller{model: s.Model()}
	resp, err := s.callModel(ctx, from)
	switch {
	case ctx.Err() != nil:
		// Interrupted while the model was answering. The partial answer
		// is dropped, so the history still ends with the user's message,
		// and the next message is added to that one.
		return EndInterrupted

	case err != nil:
		s.emit(Event{Type: EvError, Text: err.Error()})
		return EndError

	case resp.StopReason == llm.StopRefusal:
		// A refusal can cut a tool call off part way, so nothing in the
		// answer is run or kept.
		s.emit(Event{Type: EvError, Text: "the model declined this request (" + resp.Detail + ")"})
		return EndRefusal
	}
	s.addMessage(resp.Message)
	s.size.measured(from.model, resp, len(s.history))

	results := s.answerToolCalls(ctx, from, resp)
	if ctx.Err() != nil {
		// Interrupted while tools ran. Their results still go into the
		// history (they say the tool was stopped), because every tool
		// call needs a result. A message that interrupted starts the
		// next turn.
		s.addUserBlocks(results)
		return EndInterrupted
	}

	newMessages := s.takeWaiting()
	if len(newMessages) > 0 {
		s.emit(Event{Type: EvSteered, Text: fmt.Sprintf("%d message(s)", len(newMessages))})
	}
	if len(results) == 0 && len(newMessages) == 0 {
		return EndDone
	}

	// Tool results first, then the new messages; they become one user
	// message.
	s.addUserBlocks(results)
	s.addUserMessages(newMessages, true)
	return ""
}

// callModel sends the history to the session's model, streaming its text
// to the log as it arrives.
func (s *Session) callModel(ctx context.Context, from caller) (*llm.Response, error) {
	model, err := s.agent.Models.Get(from.model)
	if err != nil {
		return nil, err
	}
	onText := func(text string) {
		s.emit(Event{Type: EvTextDelta, Text: text})
	}
	return s.stream(ctx, model, s.request(from), &s.size, s.replaceHistory, onText)
}

// caller is the model making tool calls.
type caller struct {
	model string
	// delegated is set for a model working on a delegated task. Such a
	// model cannot delegate further.
	delegated bool
}

// eventModel is the Model of the caller's tool events: only set when it is
// not the session's own model.
func (c caller) eventModel() string {
	if c.delegated {
		return c.model
	}
	return ""
}

// answerToolCalls runs the tool calls in a model response and returns
// their results, in the same order.
func (s *Session) answerToolCalls(ctx context.Context, from caller, resp *llm.Response) []llm.Block {
	calls := resp.ToolUses()
	if len(calls) == 0 {
		return nil
	}

	if resp.StopReason == llm.StopMaxTokens {
		// The response was cut off, so the last call's input may be
		// incomplete. Run nothing; ask the model to try again.
		results := make([]llm.Block, len(calls))
		for i, call := range calls {
			results[i] = toolError(call.ToolUseID, "Not run: your response hit max_tokens before this tool input "+
				"was complete. Call it again, with smaller inputs if needed.")
		}
		return results
	}

	return s.runTools(ctx, from, calls)
}

// runTools runs tool calls at the same time and returns their results in
// call order.
func (s *Session) runTools(ctx context.Context, from caller, calls []llm.Block) []llm.Block {
	results := make([]llm.Block, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		s.emit(Event{Type: EvToolCall, Name: call.ToolName, ToolUseID: call.ToolUseID, Input: call.Input,
			Model: from.eventModel()})
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = s.runTool(ctx, from, call)
		}()
	}
	wg.Wait()
	s.limitResults(from.model, results)
	return results
}

// runTool runs one tool call, adds a tool_result event and returns the
// result for the model.
func (s *Session) runTool(ctx context.Context, from caller, call llm.Block) llm.Block {
	output, err := s.callTool(ctx, from, call.ToolName, call.Input)
	if ctx.Err() != nil {
		err = errors.New("interrupted by the user before this tool finished")
	}

	result := llm.Block{Type: llm.BlockToolResult, ToolUseID: call.ToolUseID, Text: output}
	if err != nil {
		result = toolError(call.ToolUseID, err.Error())
	}

	s.emit(Event{
		Type:      EvToolResult,
		Name:      call.ToolName,
		ToolUseID: call.ToolUseID,
		Text:      truncate(result.Text, 2000), // the model gets it all; clients get a preview
		IsError:   result.IsError,
		Model:     from.eventModel(),
	})
	return result
}

// callTool finds a tool by name, checks the input against its schema and
// calls it.
func (s *Session) callTool(ctx context.Context, from caller, name string, input json.RawMessage) (string, error) {
	if name == DelegateTool && !from.delegated {
		return s.delegate(ctx, from.model, input)
	}
	tool, ok := s.agent.Tools.Get(name)
	if !ok {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	if err := tools.Validate(tool.Schema(), input); err != nil {
		return "", fmt.Errorf("not run: %v. Raw input: %s", err, truncate(string(input), 500))
	}
	return tool.Call(ctx, input)
}

// toolError is a failed tool result.
func toolError(toolUseID, text string) llm.Block {
	return llm.Block{Type: llm.BlockToolResult, ToolUseID: toolUseID, Text: text, IsError: true}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
