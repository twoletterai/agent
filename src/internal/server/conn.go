package server

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/coder/websocket"

	"github.com/twoletterai/agent/src/internal/session"
	"github.com/twoletterai/agent/src/pkg/protocol"
)

// maxMessageBytes caps one message from a client. A larger one ends the
// connection.
const maxMessageBytes = 1024 * 1024

// loginTimeout is how long a client may stay connected without logging in.
const loginTimeout = time.Minute

// writeTimeout is how long a client may take to accept one message before
// the connection is dropped.
const writeTimeout = 30 * time.Second

// conn is one client connection. serve handles its requests one at a
// time, in order. Each attached session has a goroutine that sends the
// session's events; writes to the WebSocket may overlap safely.
type conn struct {
	server *Server
	ws     *websocket.Conn
	ctx    context.Context // ends with the connection
	from   string          // the client's address, for the log

	// Only the serve goroutine touches the fields below.
	loggedIn bool
	attached map[string]*attachment
}

// attachment is a session whose events this connection receives.
type attachment struct {
	stop chan struct{} // closed to stop sending
	done chan struct{} // closed when sending has stopped
}

// serve handles requests until the connection ends.
func (c *conn) serve() {
	timer := time.AfterFunc(loginTimeout, func() { c.ws.CloseNow() })
	defer timer.Stop()

	for {
		_, data, err := c.ws.Read(c.ctx)
		if err != nil {
			return
		}
		c.handle(data)
		if c.loggedIn {
			timer.Stop()
		}
	}
}

// handle runs one request and replies, unless it is a notification.
func (c *conn) handle(data []byte) {
	var req protocol.Message
	if !json.Valid(data) {
		c.replyError(nil, protocol.CodeParse, "not valid JSON")
		return
	}
	if err := json.Unmarshal(data, &req); err != nil {
		c.replyError(nil, protocol.CodeInvalidRequest, "want one JSON-RPC request object; batches are not supported")
		return
	}
	if !validRequestID(req.ID) {
		c.replyError(nil, protocol.CodeInvalidRequest, "id must be a string or a number")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		c.replyError(req.ID, protocol.CodeInvalidRequest, `want "jsonrpc": "2.0" and a method`)
		return
	}

	result, after, err := c.call(req.Method, req.Params)
	if req.ID != nil {
		if err != nil {
			c.replyError(req.ID, errorCode(err), err.Error())
		} else {
			c.write(reply{JSONRPC: "2.0", ID: req.ID, Result: result})
		}
	}
	if after != nil {
		after()
	}
}

// validRequestID accepts a string, a number, or no id (a notification).
func validRequestID(id json.RawMessage) bool {
	if id == nil {
		return true
	}
	return id[0] == '"' || id[0] == '-' || (id[0] >= '0' && id[0] <= '9')
}

type reply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // null when the request's id is unknown
	Result  any             `json:"result"`
}

type errorReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   protocol.Error  `json:"error"`
}

type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type eventParams struct {
	Session string        `json:"session"`
	Event   session.Event `json:"event"`
}

func (c *conn) replyError(id json.RawMessage, code int, message string) {
	c.write(errorReply{JSONRPC: "2.0", ID: id, Error: protocol.Error{Code: code, Message: message}})
}

func (c *conn) notify(method string, params any) error {
	return c.write(notification{JSONRPC: "2.0", Method: method, Params: params})
}

// write sends one message. A failed write ends the
// connection.
func (c *conn) write(message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		c.server.Log.Error("could not encode a message", "err", err)
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, data); err != nil {
		c.ws.CloseNow()
		return err
	}
	return nil
}

// attach starts sending a session's events after since. If the session
// was already attached, it starts over from since.
func (c *conn) attach(sess *session.Session, since int64) {
	c.detach(sess.ID)
	a := &attachment{stop: make(chan struct{}), done: make(chan struct{})}
	c.attached[sess.ID] = a
	go func() {
		defer close(a.done)
		c.sendEvents(sess, since, a.stop)
	}()
}

// detach stops sending a session's events, and waits until the last one
// is out. It does nothing if the session is not attached.
func (c *conn) detach(id string) {
	a, ok := c.attached[id]
	if !ok {
		return
	}
	delete(c.attached, id)
	close(a.stop)
	<-a.done
}

func (c *conn) detachAll() {
	c.ws.CloseNow() // unblocks a write in progress
	for id := range c.attached {
		c.detach(id)
	}
}

// sendEvents sends the events after since, then each new one, until stop
// is closed, the connection ends or the session's log ends the
// subscription.
func (c *conn) sendEvents(sess *session.Session, since int64, stop <-chan struct{}) {
	backlog, live, unsubscribe := sess.Log.Subscribe(since)
	defer unsubscribe()

	last := since
	send := func(event session.Event) bool {
		select {
		case <-stop:
			return false
		default:
		}
		last = event.Seq
		return c.notify(protocol.NotifyEvent, eventParams{Session: sess.ID, Event: event}) == nil
	}

	for _, event := range backlog {
		if !send(event) {
			return
		}
	}
	for {
		select {
		case <-stop:
			return
		case <-c.ctx.Done():
			return
		case event, ok := <-live:
			if !ok {
				reason := protocol.DetachedFellBehind
				if sess.Log.Closed() {
					reason = protocol.DetachedClosed
				}
				c.notify(protocol.NotifyDetached,
					protocol.Detached{Session: sess.ID, Reason: reason, LastSeq: last})
				return
			}
			if !send(event) {
				return
			}
		}
	}
}

// decodeParams reads a method's params into v. Unknown fields are an
// error, so a misspelled one is reported and not silently ignored.
func decodeParams(params json.RawMessage, v any) error {
	if params == nil {
		params = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalidParams("bad params: " + err.Error())
	}
	return nil
}
