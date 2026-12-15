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

	msg := anthropic.BetaMessage{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return nil, err
		}
		if d, ok := ev.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			if t, ok := d.Delta.AsAny().(anthropic.BetaTextDelta); ok {
				onText(t.Text)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, describeAnthropicError(err)
	}
	return fromAnthropic(&msg), nil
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
		params.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(p.cfg.Effort)}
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
	for _, d := range defs {
		t := anthropic.BetaToolParam{
			Name:        d.Name,
			Description: anthropic.String(d.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: d.Properties, Required: d.Required},
			// Large inputs (file contents) stream as they are generated. The
			// session validates every input before running a tool.
			EagerInputStreaming: anthropic.Bool(true),
		}
		out = append(out, anthropic.BetaToolUnionParam{OfTool: &t})
	}
	return out
}

func toAnthropicMessages(msgs []Message) []anthropic.BetaMessageParam {
	out := make([]anthropic.BetaMessageParam, 0, len(msgs))
	for _, m := range msgs {
		var blocks []anthropic.BetaContentBlockParamUnion
		for _, b := range m.Blocks {
			switch b.Type {
			case BlockText:
				blocks = append(blocks, anthropic.NewBetaTextBlock(b.Text))
			case BlockToolUse:
				blocks = append(blocks, anthropic.BetaContentBlockParamUnion{OfToolUse: &anthropic.BetaToolUseBlockParam{
					ID: b.ToolUseID, Name: b.ToolName, Input: b.Input,
				}})
			case BlockToolResult:
				blocks = append(blocks, anthropic.NewBetaToolResultBlock(b.ToolUseID, b.Text, b.IsError))
			case BlockOpaque:
				// Thinking blocks and anything else Claude returned that the
				// session does not interpret go back exactly as received.
				// Blocks from other providers are left out.
				if b.Provider != ProviderAnthropic {
					continue
				}
				var u anthropic.BetaContentBlockParamUnion
				if err := json.Unmarshal(b.Raw, &u); err == nil {
					blocks = append(blocks, u)
				}
			}
		}
		if len(blocks) == 0 {
			// e.g. a local model's reply that held only opaque data.
			blocks = append(blocks, anthropic.NewBetaTextBlock("(no content)"))
		}
		if m.Role == RoleAssistant {
			out = append(out, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
		} else {
			out = append(out, anthropic.NewBetaUserMessage(blocks...))
		}
	}
	return out
}

func fromAnthropic(msg *anthropic.BetaMessage) *Response {
	r := &Response{Message: Message{Role: RoleAssistant}}
	for _, b := range msg.Content {
		switch v := b.AsAny().(type) {
		case anthropic.BetaTextBlock:
			r.Message.Blocks = append(r.Message.Blocks, Block{Type: BlockText, Text: v.Text})
		case anthropic.BetaToolUseBlock:
			r.Message.Blocks = append(r.Message.Blocks, Block{
				Type: BlockToolUse, ToolUseID: v.ID, ToolName: v.Name, Input: json.RawMessage(v.JSON.Input.Raw()),
			})
		default:
			r.Message.Blocks = append(r.Message.Blocks, Block{
				Type: BlockOpaque, Provider: ProviderAnthropic, Raw: json.RawMessage(b.RawJSON()),
			})
		}
	}
	switch msg.StopReason {
	case anthropic.BetaStopReasonToolUse:
		r.StopReason = StopToolUse
	case anthropic.BetaStopReasonMaxTokens:
		r.StopReason = StopMaxTokens
	case anthropic.BetaStopReasonRefusal:
		r.StopReason = StopRefusal
		r.Detail = string(msg.StopDetails.Category)
	default:
		r.StopReason = StopEnd
	}
	return r
}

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
