// Package llm connects sessions to the Claude API.
package llm

import (
	"context"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Claude streams responses from the Claude API.
type Claude struct {
	client anthropic.Client
}

// New uses the SDK's default credentials: ANTHROPIC_API_KEY, or a profile
// from `ant auth login`.
func New() *Claude {
	return &Claude{client: anthropic.NewClient()}
}

// Stream sends one request and accumulates the streamed response. Cancelling
// ctx closes the HTTP stream, which stops generation.
func (c *Claude) Stream(ctx context.Context, params anthropic.BetaMessageNewParams, onText func(string)) (*anthropic.BetaMessage, error) {
	stream := c.client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()

	msg := &anthropic.BetaMessage{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return nil, err
		}
		if d, ok := ev.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			if t, ok := d.Delta.AsAny().(anthropic.BetaTextDelta); ok && onText != nil {
				onText(t.Text)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return msg, nil
}
