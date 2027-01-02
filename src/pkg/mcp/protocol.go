// Package mcp is a minimal implementation of the Model Context Protocol over
// newline-delimited JSON-RPC on stdin/stdout. It covers what the agent needs
// from a tool package: initialize, tools/list, tools/call and cancellation.
//
// The agent uses Client to talk to tool processes. Tools written in Go can
// use Serve to expose themselves without pulling in a larger SDK; tools in other
// languages can use any MCP server library that speaks the stdio transport.
package mcp

import (
	"encoding/json"
	"strings"
)

// ProtocolVersion is the MCP revision this package speaks.
const ProtocolVersion = "2025-06-18"

// rpcMessage is any JSON-RPC message: a request (Method and ID), a
// notification (Method, no ID) or a reply (ID with Result or Error).
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return e.Message
}

const (
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

// Tool describes one tool a server offers.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Content is one item of a tool result. Only text content is used by the
// agent; other types are summarised.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// CallResult is the result of tools/call.
type CallResult struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

// Text joins the text items of a result, one per line. Other kinds of
// content (images, ...) are named but left out.
func (r CallResult) Text() string {
	parts := make([]string, len(r.Content))
	for i, item := range r.Content {
		if item.Type == "text" {
			parts[i] = item.Text
		} else {
			parts[i] = "[" + item.Type + " content omitted]"
		}
	}
	return strings.Join(parts, "\n")
}

type initializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ClientInfo      implementation `json:"clientInfo"`
}

type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      implementation `json:"serverInfo"`
}

type implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type listToolsResult struct {
	Tools      []Tool `json:"tools"`
	NextCursor string `json:"nextCursor,omitempty"`
}

type cancelledParams struct {
	RequestID json.RawMessage `json:"requestId"`
	Reason    string          `json:"reason,omitempty"`
}
