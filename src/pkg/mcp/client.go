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
	writeMu sync.Mutex // one message at a time on w
	w       io.WriteCloser

	mu      sync.Mutex                 // guards the fields below
	nextID  int64                      // id of the last request sent
	waiting map[string]chan rpcMessage // requests waiting for a reply, by id
	err     error                      // why the connection ended; nil while open
	done    chan struct{}              // closed when the connection ends

	cmd *exec.Cmd // the server process, if StartProcess started one
}

// NewClient starts a client over an existing reader and writer. Call
// Initialize before anything else.
func NewClient(r io.Reader, w io.WriteCloser) *Client {
	c := &Client{
		w:       w,
		waiting: map[string]chan rpcMessage{},
		done:    make(chan struct{}),
	}
	go c.readReplies(r)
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
		err := cmd.Wait()
		c.fail(fmt.Errorf("mcp: server exited: %v", err))
	}()
	if err := c.Initialize(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// Initialize performs the MCP handshake.
func (c *Client) Initialize(ctx context.Context) error {
	params := initializeParams{
		ProtocolVersion: ProtocolVersion,
		Capabilities:    map[string]any{},
		ClientInfo:      implementation{Name: "twoletterai-agent", Version: "0.1.0"},
	}
	var result initializeResult
	if err := c.call(ctx, "initialize", params, &result); err != nil {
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
		var page listToolsResult
		if err := c.call(ctx, "tools/list", params, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Tools...)
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
}

// CallTool runs a tool. If ctx ends first, the server is sent a cancellation
// notice and ctx's error is returned.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (CallResult, error) {
	var result CallResult
	err := c.call(ctx, "tools/call", callParams{Name: name, Arguments: args}, &result)
	return result, err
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

// call sends a request and waits for its reply, which is decoded into
// out. If ctx ends first, the server is told to cancel the request.
func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return err
	}
	id, replyCh, err := c.newRequest()
	if err != nil {
		return err
	}
	defer c.forgetRequest(id)

	request := rpcMessage{JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: rawParams}
	if err := c.send(request); err != nil {
		return err
	}

	select {
	case reply := <-replyCh:
		if reply.Error != nil {
			return reply.Error
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(reply.Result, out)

	case <-ctx.Done():
		cancel := cancelledParams{RequestID: json.RawMessage(id), Reason: ctx.Err().Error()}
		_ = c.notify("notifications/cancelled", cancel)
		return ctx.Err()

	case <-c.done:
		return c.closedErr()
	}
}

// newRequest picks the next request id and a channel for its reply.
func (c *Client) newRequest() (id string, replyCh chan rpcMessage, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return "", nil, c.err
	}
	c.nextID++
	id = strconv.FormatInt(c.nextID, 10)
	replyCh = make(chan rpcMessage, 1)
	c.waiting[id] = replyCh
	return id, replyCh, nil
}

func (c *Client) forgetRequest(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.waiting, id)
}

func (c *Client) notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.send(rpcMessage{JSONRPC: "2.0", Method: method, Params: raw})
}

func (c *Client) send(msg rpcMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.w.Write(append(data, '\n')); err != nil {
		c.fail(err)
		return err
	}
	return nil
}

// readReplies reads messages from the server until the connection ends,
// and hands each reply to the request waiting for it.
func (c *Client) readReplies(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024) // allow lines up to 16 MiB
	for scanner.Scan() {
		var msg rpcMessage
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue // not JSON-RPC: stray logging on stdout
		}

		isRequest := msg.Method != "" && msg.ID != nil
		isNotification := msg.Method != "" && msg.ID == nil
		switch {
		case isRequest:
			// The server asks us something (sampling, roots, ...). This
			// client supports none of it.
			_ = c.send(rpcMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Error:   &RPCError{Code: codeMethodNotFound, Message: "not supported by this client"},
			})
		case isNotification:
			// Not used yet.
		default:
			c.deliverReply(msg)
		}
	}

	err := scanner.Err()
	if err == nil {
		err = io.EOF
	}
	c.fail(fmt.Errorf("mcp: read: %w", err))
}

func (c *Client) deliverReply(msg rpcMessage) {
	c.mu.Lock()
	replyCh := c.waiting[string(msg.ID)]
	c.mu.Unlock()
	if replyCh != nil {
		replyCh <- msg // buffered: never blocks
	}
}

// fail ends the connection with err. Only the first call has an effect.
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
