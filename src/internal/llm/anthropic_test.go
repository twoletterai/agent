package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A Claude reply with thinking, text and a tool call whose input streams
// in two pieces.
var anthropicStream = []string{
	`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":0}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me look"}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig123"}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Reading it."}}`,
	`{"type":"content_block_stop","index":1}`,
	`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"/x\"}"}}`,
	`{"type":"content_block_stop","index":2}`,
	`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
	`{"type":"message_stop"}`,
}

func fakeAnthropic(t *testing.T, bodies *[]map[string]any) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		*bodies = append(*bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, data := range anthropicStream {
			var ev struct{ Type string }
			json.Unmarshal([]byte(data), &ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAnthropicRoundTrip(t *testing.T) {
	var bodies []map[string]any
	srv := fakeAnthropic(t, &bodies)
	t.Setenv("TEST_KEY", "k")
	p, err := newAnthropic(ModelConfig{Name: "c", Provider: ProviderAnthropic, Model: "claude-opus-5-5",
		BaseURL: srv.URL, APIKeyEnv: "TEST_KEY", MaxTokens: 1000, Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}

	req := Request{
		System:   "sys",
		Messages: []Message{{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "read /x"}}}},
		Tools:    []ToolDef{{Name: "read_file", Properties: map[string]any{"path": map[string]any{"type": "string"}}, Required: []string{"path"}}},
	}
	var streamed strings.Builder
	resp, err := p.Stream(context.Background(), req, func(s string) { streamed.WriteString(s) })
	if err != nil {
		t.Fatal(err)
	}
	if streamed.String() != "Reading it." || resp.StopReason != StopToolUse {
		t.Fatalf("streamed %q, stop %q", streamed.String(), resp.StopReason)
	}
	if resp.Tokens != 6 {
		t.Errorf("tokens %d", resp.Tokens)
	}
	uses := resp.ToolUses()
	if len(uses) != 1 || uses[0].ToolName != "read_file" || string(uses[0].Input) != `{"path":"/x"}` {
		t.Fatalf("tool uses %+v", uses)
	}
	if b := resp.Message.Blocks[0]; b.Type != BlockOpaque || b.Provider != ProviderAnthropic {
		t.Fatalf("first block %+v", b)
	}

	// Send the reply back with a tool result: the thinking block must
	// arrive exactly as Claude produced it, signature included.
	req.Messages = append(req.Messages, resp.Message,
		Message{Role: RoleUser, Blocks: []Block{{Type: BlockToolResult, ToolUseID: "toolu_1", Text: "contents"}}})
	if _, err := p.Stream(context.Background(), req, func(string) {}); err != nil {
		t.Fatal(err)
	}
	sent, _ := json.Marshal(bodies[1]["messages"])
	for _, want := range []string{`"signature":"sig123"`, `"thinking":"let me look"`, `"tool_use_id":"toolu_1"`, `"input":{"path":"/x"}`} {
		if !strings.Contains(string(sent), want) {
			t.Errorf("second request lacks %s: %s", want, sent)
		}
	}
	if bodies[0]["fallbacks"] != "default" {
		t.Errorf("refusal fallback not requested: %v", bodies[0]["fallbacks"])
	}
	if oc, _ := bodies[0]["output_config"].(map[string]any); oc["effort"] != "high" {
		t.Errorf("effort not sent: %v", bodies[0]["output_config"])
	}
}

func TestAnthropicDropsOtherProvidersOpaqueBlocks(t *testing.T) {
	msgs := toAnthropicMessages([]Message{{Role: RoleAssistant, Blocks: []Block{
		{Type: BlockOpaque, Provider: "someone-else", Raw: json.RawMessage(`{"type":"x"}`)},
	}}})
	b, _ := json.Marshal(msgs)
	if strings.Contains(string(b), `"type":"x"`) {
		t.Fatalf("foreign block sent: %s", b)
	}
}
