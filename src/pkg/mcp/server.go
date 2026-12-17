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

// Serve answers MCP requests read from r, writing replies to w, until r
// ends or ctx is done. Tool calls run at the same time as each other, and
// a call stops when the client sends notifications/cancelled for it.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()

	conn := &serverConn{
		server:  s,
		ctx:     ctx,
		w:       w,
		tools:   map[string]ServerTool{},
		running: map[string]context.CancelFunc{},
	}
	for _, tool := range s.Tools {
		conn.tools[tool.Tool.Name] = tool
	}
	defer conn.calls.Wait()

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024) // allow lines up to 16 MiB
	for scanner.Scan() {
		var msg rpcMessage
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue // not JSON: nothing sensible to reply to
		}
		conn.handle(msg)
	}
	return scanner.Err()
}

// serverConn is one client connection to a Server.
type serverConn struct {
	server *Server
	ctx    context.Context // cancelled when Serve returns
	tools  map[string]ServerTool

	writeMu sync.Mutex // one reply at a time on w
	w       io.Writer

	calls     sync.WaitGroup                // running tool calls
	runningMu sync.Mutex                    // guards running
	running   map[string]context.CancelFunc // by request id
}

// handle answers one message from the client.
func (c *serverConn) handle(msg rpcMessage) {
	switch msg.Method {
	case "initialize":
		c.reply(msg.ID, initializeResult{
			ProtocolVersion: ProtocolVersion,
			Capabilities:    map[string]any{"tools": map[string]any{}},
			ServerInfo:      implementation{Name: c.server.Name, Version: c.server.Version},
		})

	case "ping":
		c.reply(msg.ID, struct{}{})

	case "tools/list":
		list := make([]Tool, 0, len(c.server.Tools))
		for _, tool := range c.server.Tools {
			list = append(list, tool.Tool)
		}
		c.reply(msg.ID, listToolsResult{Tools: list})

	case "tools/call":
		c.startCall(msg)

	case "notifications/cancelled":
		var params cancelledParams
		if json.Unmarshal(msg.Params, &params) == nil {
			c.cancelCall(string(params.RequestID))
		}

	default:
		// A request (it has an id) for a method we do not know gets an
		// error. Unknown notifications are ignored, as the protocol says.
		if msg.ID != nil && msg.Method != "" {
			c.replyError(msg.ID, codeMethodNotFound, "method not found: "+msg.Method)
		}
	}
}

// startCall runs a tools/call request in its own goroutine and replies
// when it finishes.
func (c *serverConn) startCall(msg rpcMessage) {
	var params callParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		c.replyError(msg.ID, codeInvalidParams, err.Error())
		return
	}
	tool, ok := c.tools[params.Name]
	if !ok {
		c.replyError(msg.ID, codeInvalidParams, "unknown tool: "+params.Name)
		return
	}

	id := string(msg.ID)
	ctx, cancel := context.WithCancel(c.ctx)
	c.runningMu.Lock()
	c.running[id] = cancel
	c.runningMu.Unlock()

	c.calls.Add(1)
	go func() {
		defer c.calls.Done()
		defer c.forgetCall(id)

		text, err := tool.Handler(ctx, params.Arguments)
		result := CallResult{Content: []Content{{Type: "text", Text: text}}}
		if err != nil {
			result = CallResult{Content: []Content{{Type: "text", Text: err.Error()}}, IsError: true}
		}
		c.reply(msg.ID, result)
	}()
}

// cancelCall stops a running call, if there is one with this id.
func (c *serverConn) cancelCall(id string) {
	c.runningMu.Lock()
	defer c.runningMu.Unlock()
	if cancel := c.running[id]; cancel != nil {
		cancel()
	}
}

// forgetCall removes a finished call.
func (c *serverConn) forgetCall(id string) {
	c.runningMu.Lock()
	defer c.runningMu.Unlock()
	if cancel := c.running[id]; cancel != nil {
		cancel() // releases the context's resources
		delete(c.running, id)
	}
}

func (c *serverConn) reply(id json.RawMessage, result any) {
	data, err := json.Marshal(result)
	if err != nil {
		c.replyError(id, codeInternal, err.Error())
		return
	}
	c.write(rpcMessage{ID: id, Result: data})
}

func (c *serverConn) replyError(id json.RawMessage, code int, message string) {
	c.write(rpcMessage{ID: id, Error: &RPCError{Code: code, Message: message}})
}

// write sends one message as one line.
func (c *serverConn) write(msg rpcMessage) {
	msg.JSONRPC = "2.0"
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.w.Write(append(data, '\n'))
}
