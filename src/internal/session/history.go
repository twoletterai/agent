package session

import (
	"github.com/twoletterai/agent/src/internal/llm"
)

// The history is the conversation sent to the model with every request.
// Only the worker goroutine changes it. Every change is also saved, so a
// restarted agent can rebuild it (see store.go).
//
// The models need roles to alternate: user, assistant, user, ... So new
// user content is added to the last message when that is already a user
// message, for example tool results followed by text the user sent while
// the tools ran.

// addMessage adds a message to the history.
func (s *Session) addMessage(m llm.Message) {
	s.history = append(s.history, m)
	s.reportSaveError(s.storage.appendMessage(m))
}

// replaceHistory swaps the whole history, after older messages were
// summarised.
func (s *Session) replaceHistory(msgs []llm.Message) {
	s.history = msgs
	s.reportSaveError(s.storage.replaceHistory(msgs))
}

// addUserBlocks adds blocks to the history as user content.
func (s *Session) addUserBlocks(blocks []llm.Block) {
	if len(blocks) == 0 {
		return
	}

	n := len(s.history)
	if n > 0 && s.history[n-1].Role == llm.RoleUser {
		last := &s.history[n-1]
		last.Blocks = append(last.Blocks, blocks...)
		s.reportSaveError(s.storage.extendLastMessage(blocks))
		return
	}

	s.addMessage(llm.Message{Role: llm.RoleUser, Blocks: blocks})
}

// addUserMessages adds client messages to the history. midTurn says the
// model was working when they arrived; they are then labelled, so the
// model knows they are new and not a reply to something it said.
func (s *Session) addUserMessages(msgs []userMessage, midTurn bool) {
	var blocks []llm.Block
	for _, m := range msgs {
		text := m.text
		switch {
		case m.mode == ModeInterrupt:
			text = "[The user interrupted your previous work with this message]\n" + text
		case midTurn:
			text = "[New message from the user, sent while you were working]\n" + text
		}
		blocks = append(blocks, llm.Block{Type: llm.BlockText, Text: text})
	}
	s.addUserBlocks(blocks)
}

// request builds the next model request: the system prompt, the history
// and the tools the model may call.
func (s *Session) request(from caller) llm.Request {
	return llm.Request{System: s.system, Messages: s.history, Tools: s.toolDefs(from)}
}

// toolDefs describes the tools a model may call.
func (s *Session) toolDefs(from caller) []llm.ToolDef {
	var defs []llm.ToolDef
	for _, tool := range s.agent.Tools.List() {
		schema := tool.Schema()
		defs = append(defs, llm.ToolDef{
			Name:        tool.Name(),
			Description: tool.Description(),
			Properties:  schema.Properties,
			Required:    schema.Required,
		})
	}
	if names := s.delegates(from.model); len(names) > 0 && !from.delegated {
		defs = append(defs, s.delegateDef(names))
	}
	return defs
}

// repairHistory is called on a session loaded from disk. If the agent
// stopped while tools were running, the history ends with tool calls that
// have no results, and the model would reject the next request. Each call
// gets an error result instead, and the turn is marked as ended.
func (s *Session) repairHistory() {
	n := len(s.history)
	if n == 0 || s.history[n-1].Role != llm.RoleAssistant {
		return
	}

	var results []llm.Block
	for _, block := range s.history[n-1].Blocks {
		if block.Type == llm.BlockToolUse {
			results = append(results, toolError(block.ToolUseID,
				"Not finished: the agent restarted while this tool was running. Run it again if it is still needed."))
		}
	}
	if len(results) == 0 {
		return
	}
	s.addMessage(llm.Message{Role: llm.RoleUser, Blocks: results})
	s.emit(Event{Type: EvTurnEnd, Reason: EndRestarted})
}
