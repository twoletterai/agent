package llm

// Claude, through the Anthropic Messages API.
//
// agent.yaml:
//
//	- name: opus
//	  provider: anthropic
//	  model: claude-opus-5-5
//	  effort: high            # optional
//	  max_tokens: 64000       # optional
//	  base_url: ...           # optional, e.g. a gateway
//	  api_key_env: ...        # optional, default ANTHROPIC_API_KEY or `ant auth login`

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

type anthropicProvider struct {
	cfg    ModelConfig
	client anthropic.Client
}

func newAnthropic(cfg ModelConfig) (*anthropicProvider, error) {
	var opts []option.RequestOption
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	if cfg.APIKeyEnv != "" {
		key := os.Getenv(cfg.APIKeyEnv)
		if key == "" {
			return nil, fmt.Errorf("environment variable %s is not set", cfg.APIKeyEnv)
		}
		opts = append(opts, option.WithAPIKey(key))
	}
	return &anthropicProvider{cfg: cfg, client: anthropic.NewClient(opts...)}, nil
}

// Stream sends one request. Cancelling ctx closes the HTTP stream, which
// stops generation.
func (p *anthropicProvider) Stream(ctx context.Context, req Request, onText func(string)) (*Response, error) {
	stream := p.client.Beta.Messages.NewStreaming(ctx, p.params(req))
	defer stream.Close()

	// The SDK assembles the streamed events into the finished message.
	// Text pieces are also passed on as they arrive.
	msg := anthropic.BetaMessage{}
	for stream.Next() {
		event := stream.Current()
		if err := msg.Accumulate(event); err != nil {
			return nil, err
		}
		if text, ok := textDelta(event); ok {
			onText(text)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, describeAnthropicError(err)
	}
	return fromAnthropic(&msg), nil
}

// textDelta returns the text in a streamed event, if it carries some.
func textDelta(event anthropic.BetaRawMessageStreamEventUnion) (string, bool) {
	blockDelta, ok := event.AsAny().(anthropic.BetaRawContentBlockDeltaEvent)
	if !ok {
		return "", false
	}
	text, ok := blockDelta.Delta.AsAny().(anthropic.BetaTextDelta)
	if !ok {
		return "", false
	}
	return text.Text, true
}

// params builds the API request from the neutral one.
func (p *anthropicProvider) params(req Request) anthropic.BetaMessageNewParams {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(p.cfg.Model),
		MaxTokens: p.cfg.MaxTokens,
		Messages:  toAnthropicMessages(req.Messages),
		Tools:     toAnthropicTools(req.Tools),
		// Cache the growing conversation prefix automatically.
		CacheControl: anthropic.BetaCacheControlEphemeralParam{},
	}
	if req.System != "" {
		params.System = []anthropic.BetaTextBlockParam{{Text: req.System}}
	}
	if p.cfg.Effort != "" {
		params.OutputConfig = anthropic.BetaOutputConfigParam{
			Effort: anthropic.BetaOutputConfigEffort(p.cfg.Effort),
		}
	}
	if p.cfg.RefusalFallback == nil || *p.cfg.RefusalFallback {
		// If the model declines on policy grounds, the API re-serves the
		// request on a fallback model it picks by refusal category.
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
	}
	return params
}

func toAnthropicTools(defs []ToolDef) []anthropic.BetaToolUnionParam {
	var out []anthropic.BetaToolUnionParam
	for _, def := range defs {
		tool := anthropic.BetaToolParam{
			Name:        def.Name,
			Description: anthropic.String(def.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: def.Properties, Required: def.Required},
			// Large inputs (file contents) stream as they are generated. The
			// session validates every input before running a tool.
			EagerInputStreaming: anthropic.Bool(true),
		}
		out = append(out, anthropic.BetaToolUnionParam{OfTool: &tool})
	}
	return out
}

func toAnthropicMessages(msgs []Message) []anthropic.BetaMessageParam {
	out := make([]anthropic.BetaMessageParam, 0, len(msgs))
	for _, m := range msgs {
		var blocks []anthropic.BetaContentBlockParamUnion
		for _, block := range m.Blocks {
			if converted, ok := toAnthropicBlock(block); ok {
				blocks = append(blocks, converted)
			}
		}
		if len(blocks) == 0 {
			// The API rejects empty messages. This happens with, say, a
			// local model's reply that held only data Claude cannot use.
			blocks = append(blocks, anthropic.NewBetaTextBlock("(no content)"))
		}

		if m.Role == RoleAssistant {
			assistant := anthropic.BetaAssistantMessageParam{Content: blocks}
			out = append(out, anthropic.BetaMessageParam{OfAssistant: &assistant})
		} else {
			out = append(out, anthropic.NewBetaUserMessage(blocks...))
		}
	}
	return out
}

// toAnthropicBlock converts one block. ok is false for a block Claude
// cannot take.
func toAnthropicBlock(block Block) (converted anthropic.BetaContentBlockParamUnion, ok bool) {
	switch block.Type {
	case BlockText:
		return anthropic.NewBetaTextBlock(block.Text), true

	case BlockToolUse:
		toolUse := anthropic.BetaToolUseBlockParam{ID: block.ToolUseID, Name: block.ToolName, Input: block.Input}
		return anthropic.BetaContentBlockParamUnion{OfToolUse: &toolUse}, true

	case BlockToolResult:
		return anthropic.NewBetaToolResultBlock(block.ToolUseID, block.Text, block.IsError), true

	case BlockOpaque:
		// Thinking blocks, and anything else Claude returned that the
		// session does not interpret, go back exactly as received.
		// Opaque blocks from other providers are left out.
		if block.Provider != ProviderAnthropic {
			return converted, false
		}
		err := json.Unmarshal(block.Raw, &converted)
		return converted, err == nil
	}
	return converted, false
}

// fromAnthropic converts Claude's finished message.
func fromAnthropic(msg *anthropic.BetaMessage) *Response {
	r := &Response{Message: Message{Role: RoleAssistant}}
	r.Tokens = int(msg.Usage.InputTokens + msg.Usage.CacheReadInputTokens +
		msg.Usage.CacheCreationInputTokens + msg.Usage.OutputTokens)
	for _, content := range msg.Content {
		var block Block
		switch v := content.AsAny().(type) {
		case anthropic.BetaTextBlock:
			block = Block{Type: BlockText, Text: v.Text}
		case anthropic.BetaToolUseBlock:
			input := json.RawMessage(v.JSON.Input.Raw())
			block = Block{Type: BlockToolUse, ToolUseID: v.ID, ToolName: v.Name, Input: input}
		default:
			// Kept as received, to be sent back to Claude later.
			block = Block{Type: BlockOpaque, Provider: ProviderAnthropic, Raw: json.RawMessage(content.RawJSON())}
		}
		r.Message.Blocks = append(r.Message.Blocks, block)
	}
	switch msg.StopReason {
	case anthropic.BetaStopReasonToolUse:
		r.StopReason = StopToolUse
	case anthropic.BetaStopReasonMaxTokens, anthropic.BetaStopReasonModelContextWindowExceeded:
		r.StopReason = StopMaxTokens
	case anthropic.BetaStopReasonRefusal:
		r.StopReason = StopRefusal
		r.Detail = string(msg.StopDetails.Category)
	default:
		r.StopReason = StopEnd
	}
	return r
}

// describeAnthropicError adds a hint for the common API errors.
func describeAnthropicError(err error) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case 401, 403:
			return fmt.Errorf("Claude API authentication failed: check the API key (%w)", err)
		case 429:
			return fmt.Errorf("Claude API rate limit reached; try again shortly (%w)", err)
		default:
			return fmt.Errorf("Claude API error %d: %w", apiErr.StatusCode, err)
		}
	}
	return err
}
