package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"
)

func pipePair(t *testing.T, s *Server) *Client {
	t.Helper()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Serve(ctx, sr, sw)
	c := NewClient(cr, cw)
	t.Cleanup(func() { c.Close() })
	if err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestListAndCall(t *testing.T) {
	c := pipePair(t, &Server{Name: "t", Version: "1", Tools: []ServerTool{{
		Tool: Tool{Name: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			return string(args), nil
		},
	}}})
	tools, err := c.ListTools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools=%v err=%v", tools, err)
	}
	res, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{"a":1}`))
	if err != nil || res.Text() != `{"a":1}` {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestCancelReachesServer(t *testing.T) {
	cancelled := make(chan struct{})
	c := pipePair(t, &Server{Name: "t", Version: "1", Tools: []ServerTool{{
		Tool: Tool{Name: "slow", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			<-ctx.Done()
			close(cancelled)
			return "", ctx.Err()
		},
	}}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.CallTool(ctx, "slow", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("server handler was not cancelled")
	}
}
