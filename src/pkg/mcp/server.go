package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"sync"
)

// Handler runs one tool call. args is the raw JSON object the model sent.
// Returning an error reports it to the model as a failed tool call.
type Handler func(ctx context.Context, args json.RawMessage) (string, error)

// ServerTool is a tool and the function that runs it.
type ServerTool struct {
	Tool    Tool
	Handler Handler
}

// Server describes the tools one process offers.
type Server struct {
	Name    string
	Version string
	Tools   []ServerTool
}

// Serve answers MCP requests on r and w until r ends or ctx is done. Tool
// calls run concurrently and are cancelled when the client sends
// notifications/cancelled.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()

	var wmu sync.Mutex
	write := func(msg rpcMessage) {
		msg.JSONRPC = "2.0"
		b, _ := json.Marshal(msg)
		wmu.Lock()
		w.Write(append(b, '\n'))
		wmu.Unlock()
	}

	var mu sync.Mutex
	running := map[string]context.CancelFunc{}
	var wg sync.WaitGroup
	defer wg.Wait()

	tools := map[string]ServerTool{}
	for _, t := range s.Tools {
		tools[t.Tool.Name] = t
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var msg rpcMessage
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			res, _ := json.Marshal(initializeResult{
				ProtocolVersion: ProtocolVersion,
				Capabilities:    map[string]any{"tools": map[string]any{}},
				ServerInfo:      implementation{Name: s.Name, Version: s.Version},
			})
			write(rpcMessage{ID: msg.ID, Result: res})
		case "ping":
			write(rpcMessage{ID: msg.ID, Result: json.RawMessage("{}")})
		case "tools/list":
			list := make([]Tool, 0, len(s.Tools))
			for _, t := range s.Tools {
				list = append(list, t.Tool)
			}
			res, _ := json.Marshal(listToolsResult{Tools: list})
			write(rpcMessage{ID: msg.ID, Result: res})
		case "tools/call":
			var p callParams
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				write(rpcMessage{ID: msg.ID, Error: &RPCError{Code: codeInvalidParams, Message: err.Error()}})
				continue
			}
			t, ok := tools[p.Name]
			if !ok {
				write(rpcMessage{ID: msg.ID, Error: &RPCError{Code: codeInvalidParams, Message: "unknown tool: " + p.Name}})
				continue
			}
			callCtx, cancel := context.WithCancel(ctx)
			id := string(msg.ID)
			mu.Lock()
			running[id] = cancel
			mu.Unlock()
			wg.Add(1)
			go func(id json.RawMessage) {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(running, string(id))
					mu.Unlock()
					cancel()
				}()
				text, err := t.Handler(callCtx, p.Arguments)
				res := CallResult{Content: []Content{{Type: "text", Text: text}}}
				if err != nil {
					res = CallResult{Content: []Content{{Type: "text", Text: err.Error()}}, IsError: true}
				}
				b, _ := json.Marshal(res)
				write(rpcMessage{ID: id, Result: b})
			}(msg.ID)
		case "notifications/cancelled":
			var p cancelledParams
			if json.Unmarshal(msg.Params, &p) == nil {
				mu.Lock()
				if cancel := running[string(p.RequestID)]; cancel != nil {
					cancel()
				}
				mu.Unlock()
			}
		default:
			if msg.ID != nil && msg.Method != "" {
				write(rpcMessage{ID: msg.ID, Error: &RPCError{Code: codeMethodNotFound, Message: "method not found: " + msg.Method}})
			}
		}
	}
	return sc.Err()
}
