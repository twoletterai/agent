package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/twoletterai/agent/src/pkg/protocol"
)

const (
	replyTimeout   = 30 * time.Second
	connectTimeout = 2 * time.Minute // long enough to type an ssh password
	pingEvery      = 20 * time.Second
	maxRetryDelay  = 15 * time.Second
	maxSendBytes   = 1024 * 1024 // the agent hangs up on larger messages
)

var errOffline = errors.New("not connected to the agent")

// event is one entry of a session's log; see docs/protocol.md.
type event struct {
	Seq       int64           `json:"seq"`
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
	IsError   bool            `json:"is_error"`
	Reason    string          `json:"reason"`
	Model     string          `json:"model"`
}

// What a link tells the UI.
type (
	eventMsg struct {
		Session string `json:"session"`
		Event   event  `json:"event"`
	}
	onlineMsg struct { // connected, and attached to a session
		info     protocol.Info
		attached protocol.Session
	}
	offlineMsg struct {
		err   error
		fatal bool // it will not try again
	}
	closedMsg struct{ session string } // deleted, or the agent is stopping
)

// link keeps a connection to the agent, attached to one session. After a
// lost connection it connects again and carries on from the last event.
type link struct {
	addr, sshHost, token string

	mu      sync.Mutex
	ws      *websocket.Conn // nil while offline
	info    protocol.Info
	session string
	lastSeq int64
	nextID  int64
	pending map[string]chan protocol.Message // requests waiting for a reply, by id
}

func newLink(addr, sshHost, token, session string) *link {
	return &link{addr: addr, sshHost: sshHost, token: token, session: session,
		pending: map[string]chan protocol.Message{}}
}

// connect dials and logs in. mayAsk lets ssh ask for a password.
func (l *link) connect(ctx context.Context, mayAsk bool) error {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	var tunnel *sshConn
	options := &websocket.DialOptions{}
	if l.sshHost != "" {
		options.HTTPClient = &http.Client{Transport: &http.Transport{
			DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
				conn, err := dialSSH(l.sshHost, addr, mayAsk)
				if err != nil {
					return nil, err
				}
				tunnel = conn
				return conn, nil
			},
		}}
	}
	ws, _, err := websocket.Dial(ctx, l.addr, options)
	if err != nil {
		if tunnel != nil {
			err = tunnel.failure(err)
			tunnel.Close()
		}
		return fmt.Errorf("connect: %w", err)
	}
	ws.SetReadLimit(64 * 1024 * 1024)

	info, err := login(ctx, ws, l.token)
	if err != nil {
		ws.CloseNow()
		return fmt.Errorf("log in: %w", err)
	}
	l.mu.Lock()
	l.ws, l.info = ws, info
	l.mu.Unlock()
	return nil
}

// login must come first, so the next message is its reply.
func login(ctx context.Context, ws *websocket.Conn, token string) (info protocol.Info, err error) {
	params, _ := json.Marshal(protocol.LoginParams{Token: token})
	err = wsjson.Write(ctx, ws, protocol.Message{
		JSONRPC: "2.0", ID: json.RawMessage("0"), Method: protocol.MethodLogin, Params: params})
	if err != nil {
		return info, err
	}
	var reply protocol.Message
	if err := wsjson.Read(ctx, ws, &reply); err != nil {
		return info, err
	}
	if reply.Error != nil {
		return info, reply.Error
	}
	err = json.Unmarshal(reply.Result, &info)
	return info, err
}

// run serves the connection that connect made, and makes new ones when it is
// lost, until ctx ends or the agent refuses the login.
func (l *link) run(ctx context.Context, send func(tea.Msg)) {
	delay := time.Second
	for {
		if l.conn() != nil {
			started := time.Now()
			err := l.serve(ctx, send)
			if ctx.Err() != nil {
				return
			}
			send(offlineMsg{err: err})
			if time.Since(started) > maxRetryDelay {
				delay = time.Second
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, maxRetryDelay)

		if err := l.connect(ctx, false); err != nil {
			var refused *protocol.Error
			fatal := errors.As(err, &refused)
			if ctx.Err() == nil {
				send(offlineMsg{err: err, fatal: fatal})
			}
			if fatal {
				return
			}
		}
	}
}

// serve attaches to the session and passes on what arrives, until the
// connection ends.
func (l *link) serve(ctx context.Context, send func(tea.Msg)) error {
	ws := l.conn()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer l.drop(ws)

	go ping(ctx, ws)
	go func() {
		attached, err := l.attach(ctx)
		if err != nil {
			if ctx.Err() == nil {
				send(noticeMsg{text: "attach: " + err.Error(), bad: true})
			}
			return
		}
		l.mu.Lock()
		info := l.info
		l.mu.Unlock()
		send(onlineMsg{info: info, attached: attached})
	}()

	for {
		var msg protocol.Message
		if err := wsjson.Read(ctx, ws, &msg); err != nil {
			return errors.New("lost the connection to the agent")
		}
		switch msg.Method {
		case protocol.NotifyEvent:
			var params eventMsg
			if err := json.Unmarshal(msg.Params, &params); err != nil {
				return err
			}
			if l.fresh(params.Session, params.Event.Seq) {
				send(params)
			}
		case protocol.NotifyDetached:
			var params protocol.Detached
			if err := json.Unmarshal(msg.Params, &params); err != nil {
				return err
			}
			if params.Reason == protocol.DetachedFellBehind {
				go l.attach(ctx) // carry on from lastSeq
			} else {
				send(closedMsg{params.Session})
			}
		case "":
			l.mu.Lock()
			if reply := l.pending[string(msg.ID)]; reply != nil {
				delete(l.pending, string(msg.ID))
				reply <- msg // has room
			}
			l.mu.Unlock()
		}
	}
}

// fresh records an event of the current session as seen. It is false for
// one seen before and for other sessions'.
func (l *link) fresh(session string, seq int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if session != l.session || seq <= l.lastSeq {
		return false
	}
	l.lastSeq = seq
	return true
}

// ping ends a connection whose other end has silently gone, such as after
// this computer slept.
func ping(ctx context.Context, ws *websocket.Conn) {
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pingCtx, cancel := context.WithTimeout(ctx, replyTimeout)
		err := ws.Ping(pingCtx)
		cancel()
		if err != nil {
			ws.CloseNow()
			return
		}
	}
}

func (l *link) conn() *websocket.Conn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ws
}

// drop forgets a connection that ended, and fails the requests on it.
func (l *link) drop(ws *websocket.Conn) {
	ws.CloseNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ws = nil
	for id, reply := range l.pending {
		close(reply)
		delete(l.pending, id)
	}
}

func (l *link) close() {
	if ws := l.conn(); ws != nil {
		ws.CloseNow()
	}
}

// call makes a request and waits for its reply, which is decoded into
// result unless that is nil.
func (l *link) call(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, replyTimeout)
	defer cancel()

	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if len(raw) > maxSendBytes-1024 {
		return errors.New("too long: the agent accepts up to 1 MiB")
	}
	reply := make(chan protocol.Message, 1)
	l.mu.Lock()
	ws := l.ws
	if ws == nil {
		l.mu.Unlock()
		return errOffline
	}
	l.nextID++
	id := strconv.FormatInt(l.nextID, 10)
	l.pending[id] = reply
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.pending, id)
		l.mu.Unlock()
	}()

	err = wsjson.Write(ctx, ws, protocol.Message{
		JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: raw})
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return errors.New("the agent did not reply")
	case msg, ok := <-reply:
		if !ok {
			return errors.New("the connection was lost before the agent replied")
		}
		if msg.Error != nil {
			return msg.Error
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(msg.Result, result)
	}
}

// attach asks for the current session's events after the last one seen.
func (l *link) attach(ctx context.Context) (attached protocol.Session, err error) {
	l.mu.Lock()
	params := protocol.AttachParams{Session: l.session, Since: l.lastSeq, Create: true}
	l.mu.Unlock()
	err = l.call(ctx, protocol.MethodAttach, params, &attached)
	return attached, err
}

// switchTo leaves the current session and attaches to another from its start.
func (l *link) switchTo(ctx context.Context, session string) (protocol.Session, error) {
	l.mu.Lock()
	old := l.session
	l.mu.Unlock()
	// Wait for this, so that no late event of the old session follows. If
	// it fails, the connection is gone and so is the attachment.
	l.call(ctx, protocol.MethodDetach, protocol.SessionParams{Session: old}, nil)
	l.mu.Lock()
	l.session, l.lastSeq = session, 0
	l.mu.Unlock()
	return l.attach(ctx)
}
