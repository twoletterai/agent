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
	// Asks for the token counts, in a last chunk.
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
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
	Usage *struct {
		TotalTokens int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// --- request ---------------------------------------------------------------

func (p *openAIProvider) Stream(ctx context.Context, req Request, onText func(string)) (*Response, error) {
	httpReq, err := p.newHTTPRequest(ctx, req)
	if err != nil {
		return nil, err
	}

	resp, err := p.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.cfg.BaseURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("%s: HTTP %d: %s", httpReq.URL, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return readOpenAIStream(resp.Body, onText)
}

// newHTTPRequest builds the POST to /chat/completions.
func (p *openAIProvider) newHTTPRequest(ctx context.Context, req Request) (*http.Request, error) {
	wire := oaRequest{
		Model:     p.cfg.Model,
		Messages:  toOpenAIMessages(req),
		Tools:     toOpenAITools(req.Tools),
		MaxTokens: p.cfg.MaxTokens,
		Stream:    true,
	}
	wire.StreamOptions.IncludeUsage = true
	body, err := json.Marshal(wire)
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
	return httpReq, nil
}

// toOpenAIMessages turns the conversation into Chat Completions messages.
func toOpenAIMessages(req Request) []oaMessage {
	var out []oaMessage
	if req.System != "" {
		out = append(out, oaMessage{Role: "system", Content: ptr(req.System)})
	}
	for _, m := range req.Messages {
		if m.Role == RoleAssistant {
			out = append(out, toOpenAIAssistant(m))
		} else {
			out = append(out, toOpenAIUser(m)...)
		}
	}
	return out
}

// toOpenAIAssistant turns an assistant message into one message with its
// text and tool calls. Opaque blocks (Claude's thinking) are left out.
func toOpenAIAssistant(m Message) oaMessage {
	out := oaMessage{Role: "assistant"}
	var text []string
	for _, block := range m.Blocks {
		switch block.Type {
		case BlockText:
			text = append(text, block.Text)
		case BlockToolUse:
			call := oaToolCall{ID: block.ToolUseID, Type: "function"}
			call.Function.Name = block.ToolName
			call.Function.Arguments = string(block.Input)
			out.ToolCalls = append(out.ToolCalls, call)
		}
	}
	// Content may be left out only when there are tool calls.
	if len(text) > 0 || len(out.ToolCalls) == 0 {
		out.Content = ptr(strings.Join(text, "\n"))
	}
	return out
}

// toOpenAIUser turns a user message into several messages. Chat
// Completions puts each tool result in a "tool" message of its own, right
// after the assistant message that made the call. Any text the user sent
// comes after those, as one "user" message.
func toOpenAIUser(m Message) []oaMessage {
	var out []oaMessage
	var text []string
	for _, block := range m.Blocks {
		switch block.Type {
		case BlockToolResult:
			content := block.Text
			if block.IsError {
				content = "Error: " + content
			}
			out = append(out, oaMessage{Role: "tool", ToolCallID: block.ToolUseID, Content: ptr(content)})
		case BlockText:
			text = append(text, block.Text)
		}
	}
	if len(text) > 0 {
		out = append(out, oaMessage{Role: "user", Content: ptr(strings.Join(text, "\n\n"))})
	}
	return out
}

func toOpenAITools(defs []ToolDef) []oaTool {
	var out []oaTool
	for _, def := range defs {
		tool := oaTool{Type: "function"}
		tool.Function.Name = def.Name
		tool.Function.Description = def.Description
		tool.Function.Parameters = map[string]any{"type": "object", "properties": def.Properties}
		if len(def.Required) > 0 {
			tool.Function.Parameters["required"] = def.Required
		}
		out = append(out, tool)
	}
	return out
}

// --- response ----------------------------------------------------------------

// readOpenAIStream reads the streamed answer: server-sent events, each a
// "data: {json}" line, ending with "data: [DONE]".
func readOpenAIStream(body io.Reader, onText func(string)) (*Response, error) {
	acc := &oaAccumulator{onText: onText, calls: map[int]*oaToolCall{}}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024) // allow lines up to 16 MiB
	for scanner.Scan() {
		data, isData := strings.CutPrefix(scanner.Text(), "data:")
		if !isData {
			continue // blank lines, comments and other fields
		}
		data = strings.TrimSpace(data)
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
		acc.add(chunk)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return acc.response(), nil
}

// oaAccumulator collects the pieces of a streamed answer.
type oaAccumulator struct {
	onText       func(string)
	text         strings.Builder
	calls        map[int]*oaToolCall // by index: a call's pieces share it
	finishReason string
	tokens       int
}

func (a *oaAccumulator) add(chunk oaChunk) {
	if chunk.Usage != nil {
		a.tokens = chunk.Usage.TotalTokens
	}
	for _, choice := range chunk.Choices {
		if choice.Delta.Content != "" {
			a.text.WriteString(choice.Delta.Content)
			a.onText(choice.Delta.Content)
		}
		for _, piece := range choice.Delta.ToolCalls {
			a.addToolCallPiece(piece)
		}
		if choice.FinishReason != "" {
			a.finishReason = choice.FinishReason
		}
	}
}

// addToolCallPiece adds to a tool call. The first piece of a call has its
// id and name; the arguments arrive as pieces of a JSON string.
func (a *oaAccumulator) addToolCallPiece(piece oaToolCall) {
	call := a.calls[piece.Index]
	if call == nil {
		call = &oaToolCall{}
		a.calls[piece.Index] = call
	}
	if piece.ID != "" {
		call.ID = piece.ID
	}
	if piece.Function.Name != "" {
		call.Function.Name = piece.Function.Name
	}
	call.Function.Arguments += piece.Function.Arguments
}

// response builds the finished answer.
func (a *oaAccumulator) response() *Response {
	r := &Response{Message: Message{Role: RoleAssistant}, Tokens: a.tokens}
	if a.text.Len() > 0 {
		r.Message.Blocks = append(r.Message.Blocks, Block{Type: BlockText, Text: a.text.String()})
	}

	indexes := make([]int, 0, len(a.calls))
	for index := range a.calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		r.Message.Blocks = append(r.Message.Blocks, toolUseBlock(index, a.calls[index]))
	}

	switch {
	case a.finishReason == "length":
		r.StopReason = StopMaxTokens
	case a.finishReason == "content_filter":
		r.StopReason = StopRefusal
		r.Detail = "content_filter"
	case len(a.calls) > 0:
		// Usually "tool_calls", but some servers say "stop" even then.
		r.StopReason = StopToolUse
	default:
		r.StopReason = StopEnd
	}
	return r
}

// toolUseBlock turns a finished tool call into a block. Some local models
// produce arguments that are not valid JSON; they are wrapped so the
// conversation stays valid for every provider, and the session's input
// check tells the model what went wrong.
func toolUseBlock(index int, call *oaToolCall) Block {
	id := call.ID
	if id == "" {
		id = fmt.Sprintf("call_%d", index) // some servers leave ids out
	}

	args := call.Function.Arguments
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	if !json.Valid([]byte(args)) {
		wrapped, _ := json.Marshal(map[string]string{"unparseable_arguments": args})
		args = string(wrapped)
	}

	return Block{Type: BlockToolUse, ToolUseID: id, ToolName: call.Function.Name, Input: json.RawMessage(args)}
}

func ptr(s string) *string {
	return &s
}
