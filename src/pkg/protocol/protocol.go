// Package protocol holds the messages between the agent and its clients:
// JSON-RPC 2.0, one message per WebSocket text frame. docs/protocol.md describes it for people writing clients.
package protocol

import "encoding/json"

// Version is raised when a change would break existing clients.
const Version = 1

// Methods a client calls.
const (
	MethodLogin     = "auth.login" // must come first
	MethodInfo      = "agent.info"
	MethodTools     = "tools.list"
	MethodList      = "session.list"
	MethodCreate    = "session.create"
	MethodDelete    = "session.delete"
	MethodAttach    = "session.attach"
	MethodDetach    = "session.detach"
	MethodSend      = "session.send"
	MethodInterrupt = "session.interrupt"
	MethodSearch    = "history.search"
)

// Notifications the agent sends.
const (
	NotifyEvent    = "session.event"
	NotifyDetached = "session.detached"
)

// Error codes. The first five are defined by JSON-RPC.
const (
	CodeParse           = -32700
	CodeInvalidRequest  = -32600
	CodeMethodNotFound  = -32601
	CodeInvalidParams   = -32602
	CodeInternal        = -32603
	CodeSessionNotFound = -32001
	CodeSessionExists   = -32002
	CodeUnauthenticated = -32003
)

// Reasons for a session.detached notification.
const (
	DetachedFellBehind = "fell_behind" // attach again with since = last_seq
	DetachedClosed     = "closed"      // the session was deleted, or the agent is stopping
)

// Message is any JSON-RPC message: a request (Method and ID), a
// notification (Method, no ID) or a reply (ID with Result or Error).
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error is a JSON-RPC error object.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

// LoginParams are the params of auth.login. The result is an Info.
type LoginParams struct {
	Token string `json:"token"`
}

// Info is the result of auth.login and agent.info.
type Info struct {
	Agent           Agent    `json:"agent"`
	ProtocolVersion int      `json:"protocol_version"`
	DefaultModel    string   `json:"default_model"`
	Models          []string `json:"models"`
}

// Agent says which agent this is.
type Agent struct {
	ID       string `json:"id"`       // never changes, even if the agent is renamed
	Name     string `json:"name"`     // what people call it
	Computer string `json:"computer"` // what people call the machine it runs on
}

// Tool is one entry in the result of tools.list.
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Session describes a session.
type Session struct {
	Session string `json:"session"` // its id
	Model   string `json:"model"`
}

// SessionParams are the params of methods that only name a session:
// session.delete, session.detach and session.interrupt.
type SessionParams struct {
	Session string `json:"session"`
}

// CreateParams are the params of session.create. Both are optional.
type CreateParams struct {
	Session string `json:"session,omitempty"` // default: a random id
	Model   string `json:"model,omitempty"`   // default: the agent's default model
}

// AttachParams are the params of session.attach.
type AttachParams struct {
	Session string `json:"session"`
	Since   int64  `json:"since,omitempty"`  // replay the events after this seq
	Create  bool   `json:"create,omitempty"` // create the session if it does not exist
	Model   string `json:"model,omitempty"`  // the model of a session created this way
}

// SendParams are the params of session.send.
type SendParams struct {
	Session   string `json:"session"`
	Text      string `json:"text"`
	Mode      string `json:"mode,omitempty"`       // steer (default), interrupt or queue
	Model     string `json:"model,omitempty"`      // switch the session to this model
	MessageID string `json:"message_id,omitempty"` // repeated in the ack event
}

// SendResult is the result of session.send and session.interrupt.
type SendResult struct {
	Status string `json:"status"` // starting, at_checkpoint, interrupting, queued or idle
	Seq    int64  `json:"seq"`    // the seq of the ack event
}

// SearchParams are the params of history.search.
type SearchParams struct {
	Text    string `json:"text"`
	Session string `json:"session,omitempty"` // default: all sessions
	Limit   int    `json:"limit,omitempty"`   // default 20, at most 100
}

// SearchResult is the result of history.search.
type SearchResult struct {
	Matches []SearchMatch `json:"matches"`
	More    bool          `json:"more"` // there were more matches than the limit
}

// SearchMatch is one place where the text was found.
type SearchMatch struct {
	Session string `json:"session"`
	Line    int    `json:"line"`           // the line of the session's history.jsonl, from 1
	From    string `json:"from"`           // user, agent, tool_call or tool_result
	Tool    string `json:"tool,omitempty"` // the tool's name, for the last two
	Text    string `json:"text"`           // the match and some text around it
}

// Detached are the params of session.detached.
type Detached struct {
	Session string `json:"session"`
	Reason  string `json:"reason"`
	LastSeq int64  `json:"last_seq"` // the last event sent to this client
}
