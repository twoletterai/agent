package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

// DelegateTool is the tool a model uses to hand a task to another model,
// such as a small local model passing heavy work to a remote one.
//
// The other model works on the task alone: it starts from the task's text,
// not the conversation, has the same system prompt and tools (but this
// one), and its last answer is the tool's result.
const DelegateTool = "delegate_task"

type delegateInput struct {
	Model string `json:"model"`
	Task  string `json:"task"`
}

// delegates lists the models that model may hand tasks to: those the
// agent's owner chose, but not itself.
func (s *Session) delegates(model string) []string {
	var out []string
	for _, name := range s.agent.DelegateTo {
		if name != model {
			out = append(out, name)
		}
	}
	return out
}

// delegateDef describes the tool to a model.
func (s *Session) delegateDef(names []string) llm.ToolDef {
	var b strings.Builder
	b.WriteString("Hand a task to another model, which works on it alone with the same tools and returns its answer. " +
		"Use it for work that is too hard or too large for you. " +
		"The other model does not see this conversation: put everything it needs in the task, " +
		"such as file paths, what is known so far and what to return.\nModels:")
	for _, name := range names {
		b.WriteString("\n- " + name)
		if m, err := s.agent.Models.Get(name); err == nil && m.Description != "" {
			b.WriteString(": " + m.Description)
		}
	}
	return llm.ToolDef{
		Name:        DelegateTool,
		Description: b.String(),
		Properties: map[string]any{
			"model": map[string]any{"type": "string", "enum": names},
			"task":  map[string]any{"type": "string", "description": "The whole task, understandable on its own"},
		},
		Required: []string{"model", "task"},
	}
}

// delegate runs a task on another model and returns its answer. from is
// the model that asked.
func (s *Session) delegate(ctx context.Context, from string, raw json.RawMessage) (string, error) {
	var in delegateInput
	if err := tools.Validate(tools.Schema{Required: []string{"model", "task"}}, raw); err != nil {
		return "", err
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid input: %v", err)
	}
	allowed := false
	for _, name := range s.delegates(from) {
		allowed = allowed || name == in.Model
	}
	if !allowed {
		return "", fmt.Errorf("cannot delegate to model %q (choose from %v)", in.Model, s.delegates(from))
	}
	if strings.TrimSpace(in.Task) == "" {
		return "", errors.New("task is empty")
	}
	model, err := s.agent.Models.Get(in.Model)
	if err != nil {
		return "", err
	}

	worker := caller{model: in.Model, delegated: true}
	req := llm.Request{
		System: s.system,
		Tools:  s.toolDefs(worker),
		Messages: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText,
			Text: "[Another model, " + from + ", handed you this task. Your last message goes back to it.]\n" + in.Task}}}},
	}
	var z size
	replace := func(msgs []llm.Message) { req.Messages = msgs }
	for range s.agent.MaxSteps {
		resp, err := s.stream(ctx, model, req, &z, replace, func(string) {})
		if err != nil {
			return "", fmt.Errorf("model %s: %w", in.Model, err)
		}
		if resp.StopReason == llm.StopRefusal {
			return "", fmt.Errorf("model %s declined the task (%s)", in.Model, resp.Detail)
		}
		req.Messages = append(req.Messages, resp.Message)
		z.measured(in.Model, resp, len(req.Messages))

		results := s.answerToolCalls(ctx, worker, resp)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if len(results) == 0 {
			answer := messageText(resp.Message)
			if resp.StopReason == llm.StopMaxTokens {
				answer += "\n[cut off: the answer hit max_tokens]"
			}
			if answer == "" {
				return "", fmt.Errorf("model %s gave no answer", in.Model)
			}
			return answer, nil
		}
		req.Messages = append(req.Messages, llm.Message{Role: llm.RoleUser, Blocks: results})
	}
	return "", fmt.Errorf("model %s did not finish within %d steps", in.Model, s.agent.MaxSteps)
}

func messageText(m llm.Message) string {
	var parts []string
	for _, block := range m.Blocks {
		if block.Type == llm.BlockText && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}
