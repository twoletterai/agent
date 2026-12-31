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

func TestOpenAIStream(t *testing.T) {
	var got oaRequest
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &got)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, d := range []string{
			`{"choices":[{"delta":{"content":"Checking"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"/x\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"total_tokens":77}}`,
			`[DONE]`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", d)
		}
	}))
	defer srv.Close()

	t.Setenv("LOCAL_KEY", "secret")
	p, err := newOpenAI(ModelConfig{Name: "l", Provider: ProviderOpenAI, Model: "qwen3", BaseURL: srv.URL + "/v1", APIKeyEnv: "LOCAL_KEY", MaxTokens: 100})
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		System: "sys",
		Messages: []Message{
			{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "go"}}},
			{Role: RoleAssistant, Blocks: []Block{
				{Type: BlockOpaque, Provider: ProviderAnthropic, Raw: json.RawMessage(`{"type":"thinking"}`)},
				{Type: BlockToolUse, ToolUseID: "t1", ToolName: "list_files", Input: json.RawMessage(`{"path":"/"}`)},
			}},
			{Role: RoleUser, Blocks: []Block{
				{Type: BlockToolResult, ToolUseID: "t1", Text: "x/"},
				{Type: BlockText, Text: "also check y"},
			}},
		},
		Tools: []ToolDef{{Name: "read_file", Properties: map[string]any{}, Required: []string{"path"}}},
	}
	var streamed strings.Builder
	resp, err := p.Stream(context.Background(), req, func(s string) { streamed.WriteString(s) })
	if err != nil {
		t.Fatal(err)
	}

	if resp.Tokens != 77 {
		t.Errorf("tokens %d", resp.Tokens)
	}

	// Request translation.
	if auth != "Bearer secret" {
		t.Errorf("auth header %q", auth)
	}
	roles := []string{}
	for _, m := range got.Messages {
		roles = append(roles, m.Role)
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool,user" {
		t.Errorf("roles %v", roles)
	}
	if a := got.Messages[2]; len(a.ToolCalls) != 1 || a.ToolCalls[0].Function.Arguments != `{"path":"/"}` {
		t.Errorf("assistant message %+v", a)
	}
	if got.Messages[3].ToolCallID != "t1" || *got.Messages[4].Content != "also check y" {
		t.Errorf("tool/user messages %+v %+v", got.Messages[3], got.Messages[4])
	}
	if !got.Stream || got.MaxTokens != 100 || got.Tools[0].Function.Parameters["required"] == nil {
		t.Errorf("request %+v", got)
	}

	// Response assembly.
	if streamed.String() != "Checking" || resp.StopReason != StopToolUse {
		t.Fatalf("streamed %q stop %q", streamed.String(), resp.StopReason)
	}
	uses := resp.ToolUses()
	if len(uses) != 1 || uses[0].ToolUseID != "call_a" || string(uses[0].Input) != `{"path":"/x"}` {
		t.Fatalf("tool uses %+v", uses)
	}
}

func TestOpenAIBadArgumentsStayValidJSON(t *testing.T) {
	body := "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":"{oops"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	resp, err := readOpenAIStream(strings.NewReader(body), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	in := resp.ToolUses()[0].Input
	if !json.Valid(in) || !strings.Contains(string(in), "unparseable_arguments") {
		t.Fatalf("input %s", in)
	}
}

func TestOpenAIHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"model not loaded"}`, 404)
	}))
	defer srv.Close()
	p, _ := newOpenAI(ModelConfig{Model: "m", BaseURL: srv.URL, MaxTokens: 10})
	_, err := p.Stream(context.Background(), Request{}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "model not loaded") {
		t.Fatalf("err %v", err)
	}
}
