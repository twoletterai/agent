package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// ErrClosed is returned for calls on a client whose connection has ended.
var ErrClosed = errors.New("mcp: connection closed")

// Client is a connection to one MCP server.
type Client struct {
	w   io.WriteCloser
	wmu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[string]chan rpcMessage
	done    chan struct{}
	err     error

	cmd *exec.Cmd
}

// NewClient starts a client over an existing reader and writer. Call
// Initialize before anything else.
func NewClient(r io.Reader, w io.WriteCloser) *Client {
	c := &Client{w: w, pending: map[string]chan rpcMessage{}, done: make(chan struct{})}
	go c.readLoop(r)
	return c
}

// StartProcess runs cmd as an MCP server on its stdin and stdout and
// initializes the connection. The process's stderr is left as cmd.Stderr.
func StartProcess(ctx context.Context, cmd *exec.Cmd) (*Client, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := NewClient(stdout, stdin)
	c.cmd = cmd
	go func() {
		werr := cmd.Wait()
		c.fail(fmt.Errorf("mcp: server exited: %v", werr))
	}()
	if err := c.Initialize(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.done }

// Initialize performs the MCP handshake.
func (c *Client) Initialize(ctx context.Context) error {
	var res initializeResult
	err := c.call(ctx, "initialize", initializeParams{
		ProtocolVersion: ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo:      implementation{Name: "twoletterai-agent", Version: "0.1.0"},
	}, &res)
	if err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	return c.notify("notifications/initialized", struct{}{})
}

// ListTools returns every tool the server offers.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res listToolsResult
		if err := c.call(ctx, "tools/list", params, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			return all, nil
		}
		cursor = res.NextCursor
	}
}

// CallTool runs a tool. If ctx ends first, the server is sent a cancellation
// notice and ctx's error is returned.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (CallResult, error) {
	var res CallResult
	err := c.call(ctx, "tools/call", callParams{Name: name, Arguments: args}, &res)
	return res, err
}

// Close ends the connection and, for a process, stops it.
func (c *Client) Close() error {
	c.w.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		select {
		case <-c.done:
		case <-time.After(2 * time.Second):
			c.cmd.Process.Kill()
		}
	}
	c.fail(ErrClosed)
	return nil
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.nextID++
	id := strconv.FormatInt(c.nextID, 10)
	ch := make(chan rpcMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	if err := c.send(rpcMessage{JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: raw}); err != nil {
		return err
	}

	select {
	case msg := <-ch:
		if msg.Error != nil {
			return msg.Error
		}
		if out != nil {
			return json.Unmarshal(msg.Result, out)
		}
		return nil
	case <-ctx.Done():
		_ = c.notify("notifications/cancelled", cancelledParams{RequestID: json.RawMessage(id), Reason: ctx.Err().Error()})
		return ctx.Err()
	case <-c.done:
		return c.closedErr()
	}
}

func (c *Client) notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.send(rpcMessage{JSONRPC: "2.0", Method: method, Params: raw})
}

func (c *Client) send(msg rpcMessage) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.w.Write(append(b, '\n')); err != nil {
		c.fail(err)
		return err
	}
	return nil
}

func (c *Client) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var msg rpcMessage
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			continue // ignore lines that are not JSON-RPC (stray logging)
		}
		switch {
		case msg.Method != "" && msg.ID != nil:
			// A request from the server (sampling, roots, ...): not supported.
			_ = c.send(rpcMessage{JSONRPC: "2.0", ID: msg.ID, Error: &RPCError{Code: codeMethodNotFound, Message: "not supported by this client"}})
		case msg.Method != "":
			// Notification from the server: ignored for now.
		default:
			c.mu.Lock()
			ch := c.pending[string(msg.ID)]
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		}
	}
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	c.fail(fmt.Errorf("mcp: read: %w", err))
}

func (c *Client) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	close(c.done)
}

func (c *Client) closedErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
