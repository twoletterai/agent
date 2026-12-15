package llm

// Any server speaking OpenAI Chat Completions: llama.cpp's llama-server,
// Ollama, vLLM, LM Studio, and hosted OpenAI-compatible APIs.
//
// agent.yaml:
//
//	- name: local
//	  provider: openai
//	  model: qwen3                          # whatever the server calls it
//	  base_url: http://127.0.0.1:8080/v1    # llama-server; Ollama: http://127.0.0.1:11434/v1
//	  api_key_env: ...                      # optional; local servers need none
//	  max_tokens: 8192                      # optional
//
// This is plain HTTP and server-sent events, so it is easy to follow and
// does not depend on any one vendor's SDK.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
)

type openAIProvider struct {
	cfg    ModelConfig
	apiKey string
	http   *http.Client
}

func newOpenAI(cfg ModelConfig) (*openAIProvider, error) {
	p := &openAIProvider{cfg: cfg, http: http.DefaultClient}
	if cfg.APIKeyEnv != "" {
		p.apiKey = os.Getenv(cfg.APIKeyEnv)
		if p.apiKey == "" {
			return nil, fmt.Errorf("environment variable %s is not set", cfg.APIKeyEnv)
		}
	}
	return p, nil
}

// --- wire format ---------------------------------------------------------

type oaRequest struct {
	Model     string      `json:"model"`
	Messages  []oaMessage `json:"messages"`
	Tools     []oaTool    `json:"tools,omitempty"`
	MaxTokens int64       `json:"max_tokens"`
	Stream    bool        `json:"stream"`
}

type oaMessage struct {
	Role       string       `json:"role"` // system, user, assistant, tool
	Content    *string      `json:"content"`
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
}

type oaToolCall struct {
	Index    int    `json:"index"` // streaming only
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"` // JSON encoded as a string
	} `json:"function"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type oaChunk struct {
	Choices []struct {
		Delta struct {
			Content   string       `json:"content"`
			ToolCalls []oaToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// --- request ---------------------------------------------------------------

func (p *openAIProvider) Stream(ctx context.Context, req Request, onText func(string)) (*Response, error) {
	body, err := json.Marshal(oaRequest{
		Model:     p.cfg.Model,
		Messages:  toOpenAIMessages(req),
		Tools:     toOpenAITools(req.Tools),
		MaxTokens: p.cfg.MaxTokens,
		Stream:    true,
	})
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(p.cfg.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.cfg.BaseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("%s: HTTP %d: %s", url, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return readOpenAIStream(resp.Body, onText)
}

// toOpenAIMessages flattens the neutral conversation. Tool results become
// their own "tool" messages, which must directly follow the assistant
// message that made the calls; any user text in the same turn follows them.
func toOpenAIMessages(req Request) []oaMessage {
	var out []oaMessage
	if req.System != "" {
		out = append(out, oaMessage{Role: "system", Content: ptr(req.System)})
	}
	for _, m := range req.Messages {
		var text []string
		if m.Role == RoleAssistant {
			am := oaMessage{Role: "assistant"}
			for _, b := range m.Blocks {
				switch b.Type {
				case BlockText:
					text = append(text, b.Text)
				case BlockToolUse:
					tc := oaToolCall{ID: b.ToolUseID, Type: "function"}
					tc.Function.Name = b.ToolName
					tc.Function.Arguments = string(b.Input)
					am.ToolCalls = append(am.ToolCalls, tc)
				}
				// Opaque blocks (Claude's thinking) are not sent here.
			}
			if len(text) > 0 || len(am.ToolCalls) == 0 {
				am.Content = ptr(strings.Join(text, "\n"))
			}
			out = append(out, am)
			continue
		}
		for _, b := range m.Blocks {
			switch b.Type {
			case BlockToolResult:
				content := b.Text
				if b.IsError {
					content = "Error: " + content
				}
				out = append(out, oaMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: ptr(content)})
			case BlockText:
				text = append(text, b.Text)
			}
		}
		if len(text) > 0 {
			out = append(out, oaMessage{Role: "user", Content: ptr(strings.Join(text, "\n\n"))})
		}
	}
	return out
}

func toOpenAITools(defs []ToolDef) []oaTool {
	var out []oaTool
	for _, d := range defs {
		t := oaTool{Type: "function"}
		t.Function.Name = d.Name
		t.Function.Description = d.Description
		t.Function.Parameters = map[string]any{"type": "object", "properties": d.Properties}
		if len(d.Required) > 0 {
			t.Function.Parameters["required"] = d.Required
		}
		out = append(out, t)
	}
	return out
}

// --- response ----------------------------------------------------------------

// readOpenAIStream reads server-sent events until [DONE], assembling text
// and tool calls. Tool call arguments arrive in pieces keyed by index.
func readOpenAIStream(body io.Reader, onText func(string)) (*Response, error) {
	var text strings.Builder
	calls := map[int]*oaToolCall{}
	finish := ""

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk oaChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return nil, fmt.Errorf("bad stream data: %v", err)
		}
		if chunk.Error != nil {
			return nil, fmt.Errorf("model server: %s", chunk.Error.Message)
		}
		for _, c := range chunk.Choices {
			if c.Delta.Content != "" {
				text.WriteString(c.Delta.Content)
				onText(c.Delta.Content)
			}
			for _, d := range c.Delta.ToolCalls {
				tc := calls[d.Index]
				if tc == nil {
					tc = &oaToolCall{}
					calls[d.Index] = tc
				}
				if d.ID != "" {
					tc.ID = d.ID
				}
				if d.Function.Name != "" {
					tc.Function.Name = d.Function.Name
				}
				tc.Function.Arguments += d.Function.Arguments
			}
			if c.FinishReason != "" {
				finish = c.FinishReason
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	r := &Response{Message: Message{Role: RoleAssistant}}
	if text.Len() > 0 {
		r.Message.Blocks = append(r.Message.Blocks, Block{Type: BlockText, Text: text.String()})
	}
	indexes := make([]int, 0, len(calls))
	for i := range calls {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	for _, i := range indexes {
		tc := calls[i]
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i) // some servers omit ids
		}
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		if !json.Valid([]byte(args)) {
			// Keep the conversation valid JSON for every provider; the
			// session's input check reports the problem to the model.
			wrapped, _ := json.Marshal(map[string]string{"unparseable_arguments": args})
			args = string(wrapped)
		}
		r.Message.Blocks = append(r.Message.Blocks, Block{
			Type: BlockToolUse, ToolUseID: id, ToolName: tc.Function.Name, Input: json.RawMessage(args),
		})
	}

	switch {
	case finish == "length":
		r.StopReason = StopMaxTokens
	case finish == "content_filter":
		r.StopReason, r.Detail = StopRefusal, "content_filter"
	case len(calls) > 0: // "tool_calls", and servers that report "stop" with calls
		r.StopReason = StopToolUse
	default:
		r.StopReason = StopEnd
	}
	return r, nil
}

func ptr(s string) *string { return &s }
