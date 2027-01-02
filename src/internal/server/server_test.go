package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/twoletterai/agent/src/internal/auth"
	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/session"
	"github.com/twoletterai/agent/src/internal/tools"
	"github.com/twoletterai/agent/src/pkg/protocol"
)

// echoModel answers "ok" at once, or, when told "wait", blocks until it is
// interrupted.
type echoModel struct{}

func (echoModel) Stream(ctx context.Context, req llm.Request, onText func(string)) (*llm.Response, error) {
	blocks := req.Messages[len(req.Messages)-1].Blocks
	if blocks[len(blocks)-1].Text == "wait" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	onText("ok")
	return &llm.Response{StopReason: llm.StopEnd, Message: llm.Message{Role: llm.RoleAssistant,
		Blocks: []llm.Block{{Type: llm.BlockText, Text: "ok"}}}}, nil
}

// start runs a server and returns its address and a function to stop it.
func start(t *testing.T) (url string, stop func()) {
	t.Helper()
	models := llm.NewModelsFrom("fake", &llm.Model{ModelConfig: llm.ModelConfig{Name: "fake"}, Provider: echoModel{}})
	agent := &session.Agent{Models: models, Tools: tools.NewRegistry(), MaxSteps: 5, System: func() string { return "" }}
	store, err := session.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub := session.NewHub(agent, store)
	token, _ := auth.NewToken("secret")
	s := &Server{
		Agent: protocol.Agent{ID: "1", Name: "Bob", Computer: "Mac Mini"},
		Hub:   hub, Tools: agent.Tools, Models: models, Token: token, Log: slog.New(slog.DiscardHandler),
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Serve(ctx, listener); close(done) }()
	stop = func() { cancel(); <-done; hub.Close() }
	t.Cleanup(stop)
	return "ws://" + listener.Addr().String(), stop
}

type client struct {
	t  *testing.T
	ws *websocket.Conn
}

func dial(t *testing.T, url string) *client {
	t.Helper()
	ws, _, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	return &client{t, ws}
}

func login(t *testing.T, url string) *client {
	c := dial(t, url)
	c.ok(`{"jsonrpc":"2.0","id":0,"method":"auth.login","params":{"token":"secret"}}`)
	return c
}

func (c *client) send(raw string) {
	c.t.Helper()
	if err := c.ws.Write(context.Background(), websocket.MessageText, []byte(raw)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) readErr() (msg protocol.Message, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, data, err := c.ws.Read(ctx)
	if err == nil {
		err = json.Unmarshal(data, &msg)
	}
	return msg, err
}

func (c *client) read() protocol.Message {
	c.t.Helper()
	msg, err := c.readErr()
	if err != nil {
		c.t.Fatal(err)
	}
	return msg
}

// reply sends a request and returns its reply, skipping notifications.
func (c *client) reply(raw string) protocol.Message {
	c.t.Helper()
	c.send(raw)
	for {
		if msg := c.read(); msg.Method == "" {
			return msg
		}
	}
}

func (c *client) ok(raw string) string {
	c.t.Helper()
	msg := c.reply(raw)
	if msg.Error != nil {
		c.t.Fatalf("%s: %v", raw, msg.Error)
	}
	return string(msg.Result)
}

type event struct {
	Session string
	Event   session.Event
}

// until reads events up to one of the given type.
func (c *client) until(eventType string) (all []event) {
	c.t.Helper()
	for {
		msg := c.read()
		if msg.Method != protocol.NotifyEvent {
			continue
		}
		var e event
		json.Unmarshal(msg.Params, &e)
		all = append(all, e)
		if e.Event.Type == eventType {
			return all
		}
	}
}

func TestLoginRequired(t *testing.T) {
	url, _ := start(t)
	c := dial(t, url)
	for _, method := range []string{"agent.info", "tools.list", "session.list", "session.create", "session.delete",
		"session.attach", "session.detach", "session.send", "session.interrupt"} {
		msg := c.reply(`{"jsonrpc":"2.0","id":1,"method":"` + method + `"}`)
		if msg.Error == nil || msg.Error.Code != protocol.CodeUnauthenticated {
			t.Errorf("%s before login: %+v", method, msg)
		}
	}

	msg := c.reply(`{"jsonrpc":"2.0","id":2,"method":"auth.login","params":{"token":"wrong"}}`)
	if msg.Error == nil || msg.Error.Code != protocol.CodeUnauthenticated {
		t.Errorf("wrong token: %+v", msg)
	}
	if _, err := c.readErr(); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("after a wrong token: %v", err)
	}

	info := dial(t, url).ok(`{"jsonrpc":"2.0","id":1,"method":"auth.login","params":{"token":"secret"}}`)
	if !strings.Contains(info, `"name":"Bob","computer":"Mac Mini"`) {
		t.Errorf("login result %s", info)
	}
}

func TestOtherOriginRejected(t *testing.T) {
	url, _ := start(t)
	_, resp, err := websocket.Dial(context.Background(), url,
		&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://evil.example"}}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("connection from a web page: %v", err)
	}
}

func TestErrors(t *testing.T) {
	url, _ := start(t)
	c := login(t, url)
	c.ok(`{"jsonrpc":"2.0","id":1,"method":"session.create","params":{"session":"a"}}`)
	for raw, want := range map[string]int{
		`{`:                              protocol.CodeParse,
		`[]`:                             protocol.CodeInvalidRequest,
		`{"id":1,"method":"agent.info"}`: protocol.CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":{},"method":"agent.info"}`:                                                 protocol.CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":1,"method":"nope"}`:                                                        protocol.CodeMethodNotFound,
		`{"jsonrpc":"2.0","id":1,"method":"agent.info","params":{"x":1}}`:                                 protocol.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"method":"session.create","params":{"session":"a"}}`:                     protocol.CodeSessionExists,
		`{"jsonrpc":"2.0","id":1,"method":"session.create","params":{"session":"../a"}}`:                  protocol.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"method":"session.create","params":{"model":"x"}}`:                       protocol.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"method":"session.attach","params":{"session":"b"}}`:                     protocol.CodeSessionNotFound,
		`{"jsonrpc":"2.0","id":1,"method":"session.send","params":{"session":"b","text":"x"}}`:            protocol.CodeSessionNotFound,
		`{"jsonrpc":"2.0","id":1,"method":"session.send","params":{"session":"a"}}`:                       protocol.CodeInvalidParams,
		`{"jsonrpc":"2.0","id":1,"method":"session.send","params":{"session":"a","text":"x","mode":"y"}}`: protocol.CodeInvalidParams,
	} {
		if msg := c.reply(raw); msg.Error == nil || msg.Error.Code != want {
			t.Errorf("%s: got %+v, want code %d", raw, msg.Error, want)
		}
	}
}

func TestConversation(t *testing.T) {
	url, _ := start(t)
	c := login(t, url)
	c.ok(`{"jsonrpc":"2.0","id":1,"method":"session.attach","params":{"session":"a","create":true}}`)
	c.send(`{"jsonrpc":"2.0","id":"x","method":"session.send","params":{"session":"a","text":"hi","message_id":"m1"}}`)
	events := c.until(session.EvTurnEnd)
	first := events[0].Event
	if first.Type != session.EvAck || first.ID != "m1" || first.Text != "hi" || events[0].Session != "a" {
		t.Errorf("first event %+v", first)
	}

	// Another client resumes part way through and sees the rest, in order.
	other := login(t, url)
	other.send(`{"jsonrpc":"2.0","id":1,"method":"session.attach","params":{"session":"a","since":1}}`)
	if msg := other.read(); msg.Method != "" {
		t.Errorf("an event came before the attach reply: %+v", msg)
	}
	replay := other.until(session.EvTurnEnd)
	if len(replay) != len(events)-1 || replay[0].Event.Seq != 2 {
		t.Errorf("replayed %d of %d events", len(replay), len(events))
	}

	// A detached client gets no more events; the other still does.
	other.ok(`{"jsonrpc":"2.0","id":2,"method":"session.detach","params":{"session":"a"}}`)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"session.send","params":{"session":"a","text":"wait"}}`)
	c.until(session.EvTurnStart)
	c.send(`{"jsonrpc":"2.0","id":3,"method":"session.interrupt","params":{"session":"a"}}`)
	end := c.until(session.EvTurnEnd)
	if reason := end[len(end)-1].Event.Reason; reason != session.EndInterrupted {
		t.Errorf("turn ended with %q", reason)
	}
	other.send(`{"jsonrpc":"2.0","id":3,"method":"agent.info"}`)
	if msg := other.read(); msg.Method != "" {
		t.Errorf("event after detach: %+v", msg)
	}

	// Deleting the session tells attached clients.
	other.ok(`{"jsonrpc":"2.0","id":4,"method":"session.delete","params":{"session":"a"}}`)
	for {
		msg := c.read()
		if msg.Method == protocol.NotifyDetached {
			var d protocol.Detached
			json.Unmarshal(msg.Params, &d)
			if d.Reason != protocol.DetachedClosed || d.LastSeq == 0 {
				t.Errorf("detached %+v", d)
			}
			break
		}
	}
}

func TestStopEndsConnections(t *testing.T) {
	url, stop := start(t)
	c := login(t, url)
	c.ok(`{"jsonrpc":"2.0","id":1,"method":"session.attach","params":{"session":"a","create":true}}`)
	stop()
	for range 5 {
		if _, err := c.readErr(); err != nil {
			return
		}
	}
	t.Error("still connected")
}

func TestSearchHistory(t *testing.T) {
	url, _ := start(t)
	c := login(t, url)
	c.ok(`{"jsonrpc":"2.0","id":1,"method":"session.attach","params":{"session":"s","create":true}}`)
	c.ok(`{"jsonrpc":"2.0","id":2,"method":"session.send","params":{"session":"s","text":"find the Blue Heron"}}`)
	c.until("turn_end")

	got := c.ok(`{"jsonrpc":"2.0","id":3,"method":"history.search","params":{"text":"blue heron"}}`)
	if want := `{"matches":[{"session":"s","line":1,"from":"user","text":"find the Blue Heron"}],"more":false}`; got != want {
		t.Errorf("got %s", got)
	}
	got = c.ok(`{"jsonrpc":"2.0","id":4,"method":"history.search","params":{"text":"absent"}}`)
	if want := `{"matches":[],"more":false}`; got != want {
		t.Errorf("got %s", got)
	}
	if e := c.reply(`{"jsonrpc":"2.0","id":5,"method":"history.search","params":{"text":""}}`).Error; e == nil || e.Code != protocol.CodeInvalidParams {
		t.Errorf("empty text: %+v", e)
	}
}
