// Command agentctl is a small terminal client for the agent. It connects
// over WebSocket and logs in, prints the session's events as they stream, and sends what
// you type, including while the agent is working.
//
//	text          send a message (steer: handled at the next checkpoint)
//	/i text       interrupt and handle this instead
//	/q text       queue for after the current turn
//	/stop         interrupt without a new message
//	/model NAME   use this model from your next message on
//	/quit         exit
//
// It logs in with the token in $AGENT_TOKEN, or else in the token file.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/twoletterai/agent/src/internal/paths"
	"github.com/twoletterai/agent/src/pkg/protocol"
)

func main() {
	addr := flag.String("addr", "ws://127.0.0.1:7700", "agent address")
	name := flag.String("agent", envOr("AGENT_NAME", "agent"), "the agent's name, to find its token on this computer")
	tokenFile := flag.String("token-file", os.Getenv("AGENT_TOKEN_FILE"), "file holding the client token (default: ~/.config/agent/tokens/NAME)")
	sessionID := flag.String("session", "main", "session id (created if new)")
	since := flag.Int64("since", 0, "replay events after this seq")
	verbose := flag.Bool("v", false, "show full tool inputs and results")
	model := flag.String("model", "", "model to use (default: the session's current model)")
	flag.Parse()

	token, err := readToken(*name, *tokenFile)
	if err != nil {
		fail(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ws, _, err := websocket.Dial(ctx, *addr, nil)
	if err != nil {
		fail(err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(16 * 1024 * 1024)
	c := &client{ws: ws, session: *sessionID, lastSeq: *since}

	if err := c.login(ctx, token); err != nil {
		fail(fmt.Errorf("log in: %w", err))
	}
	if err := c.attach(ctx, *model); err != nil {
		fail(err)
	}

	go func() {
		defer cancel()
		c.printMessages(ctx, *verbose)
	}()

	c.sendTypedLines(ctx, *model)
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// readToken returns $AGENT_TOKEN, or else what the token file holds. file ""
// means the one where the agent with this name keeps its token.
func readToken(name, file string) (string, error) {
	if token := os.Getenv("AGENT_TOKEN"); token != "" {
		return token, nil
	}
	if file == "" {
		var err error
		if file, err = paths.TokenFile(name); err != nil {
			return "", err
		}
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("no client token: set $AGENT_TOKEN, -agent or -token-file (%w)", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// client is a connection to the agent, attached to one session.
type client struct {
	ws      *websocket.Conn
	session string
	nextID  atomic.Int64
	lastSeq int64 // the last event seen
}

// request sends a JSON-RPC request. Its reply arrives like any message.
func (c *client) request(ctx context.Context, method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	id := strconv.FormatInt(c.nextID.Add(1), 10)
	return wsjson.Write(ctx, c.ws, protocol.Message{
		JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: raw,
	})
}

// login must come first, so the next message is its reply.
func (c *client) login(ctx context.Context, token string) error {
	if err := c.request(ctx, protocol.MethodLogin, protocol.LoginParams{Token: token}); err != nil {
		return err
	}
	var reply protocol.Message
	if err := wsjson.Read(ctx, c.ws, &reply); err != nil {
		return err
	}
	if reply.Error != nil {
		return reply.Error
	}
	var info protocol.Info
	if err := json.Unmarshal(reply.Result, &info); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[connected to %s on %s, session %s; models: %s]\n",
		info.Agent.Name, info.Agent.Computer, c.session, strings.Join(info.Models, ", "))
	return nil
}

func (c *client) attach(ctx context.Context, model string) error {
	return c.request(ctx, protocol.MethodAttach, protocol.AttachParams{
		Session: c.session, Since: c.lastSeq, Create: true, Model: model,
	})
}

// printMessages prints events and errors until the connection ends, then
// says how to resume where it left off.
func (c *client) printMessages(ctx context.Context, verbose bool) {
	for {
		var msg protocol.Message
		if err := wsjson.Read(ctx, c.ws, &msg); err != nil {
			fmt.Fprintf(os.Stderr, "\n[disconnected: %v; resume with -since %d]\n", err, c.lastSeq)
			return
		}

		switch {
		case msg.Error != nil:
			fmt.Fprintf(os.Stderr, "[error: %s]\n", msg.Error.Message)

		case msg.Method == protocol.NotifyEvent:
			var params struct {
				Event map[string]any `json:"event"`
			}
			json.Unmarshal(msg.Params, &params)
			if seq, ok := params.Event["seq"].(float64); ok {
				c.lastSeq = int64(seq)
			}
			show(params.Event, verbose)

		case msg.Method == protocol.NotifyDetached:
			var params protocol.Detached
			json.Unmarshal(msg.Params, &params)
			if params.Reason != protocol.DetachedFellBehind {
				fmt.Fprintln(os.Stderr, "\n[the session was closed]")
				return
			}
			if err := c.attach(ctx, ""); err != nil {
				return
			}
		}
		// Other replies need no output: the events show what happened.
	}
}

// sendTypedLines reads lines from the terminal and sends each to the
// agent, until /quit or the end of input.
func (c *client) sendTypedLines(ctx context.Context, model string) {
	scanner := bufio.NewScanner(os.Stdin)
	count := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if name, ok := strings.CutPrefix(line, "/model "); ok {
			model = strings.TrimSpace(name)
			fmt.Fprintf(os.Stderr, "[next message will use model %s]\n", model)
			continue
		}

		var err error
		switch line {
		case "/quit":
			c.ws.Close(websocket.StatusNormalClosure, "")
			return
		case "/stop":
			err = c.request(ctx, protocol.MethodInterrupt, protocol.SessionParams{Session: c.session})
		default:
			count++
			mode, text := parseLine(line)
			err = c.request(ctx, protocol.MethodSend, protocol.SendParams{
				Session: c.session, Text: text, Mode: mode, Model: model,
				MessageID: "c" + strconv.Itoa(count),
			})
		}
		if err != nil {
			fail(err)
		}
	}
}

// parseLine splits a typed line into a mode and the text: /i text, /q
// text, or plain text to steer.
func parseLine(line string) (mode, text string) {
	if text, ok := strings.CutPrefix(line, "/i "); ok {
		return "interrupt", text
	}
	if text, ok := strings.CutPrefix(line, "/q "); ok {
		return "queue", text
	}
	return "steer", line
}

// show prints one event: the model's text on stdout, everything else on
// stderr in [brackets].
func show(event map[string]any, verbose bool) {
	s := func(key string) string {
		value, _ := event[key].(string)
		return value
	}
	switch s("type") {
	case "model":
		fmt.Fprintf(os.Stderr, "\n[switched to model %s]\n", s("model"))
	case "text_delta":
		fmt.Print(s("text"))
	case "turn_start":
		fmt.Fprintf(os.Stderr, "\n[%s]\n", s("model"))
	case "turn_end":
		fmt.Fprintf(os.Stderr, "\n[turn %s]\n", s("reason"))
	case "ack":
		fmt.Fprintf(os.Stderr, "[%s: %s]\n", s("id"), s("reason"))
	case "tool_call":
		by := ""
		if m := s("model"); m != "" {
			by = m + ": "
		}
		toolInput, _ := json.Marshal(event["input"])
		fmt.Fprintf(os.Stderr, "\n[%stool %s %s]\n", by, s("name"), clip(string(toolInput), verbose))
	case "tool_result":
		status := "ok"
		if event["is_error"] == true {
			status = "error"
		}
		fmt.Fprintf(os.Stderr, "[%s %s: %s]\n", s("name"), status, clip(s("text"), verbose))
	case "compacted":
		fmt.Fprintln(os.Stderr, "\n[older messages were summarised to make room]")
	case "steered":
		fmt.Fprintf(os.Stderr, "\n[handed %s to the agent]\n", s("text"))
	default:
		raw, _ := json.Marshal(event)
		fmt.Fprintf(os.Stderr, "[%s]\n", raw)
	}
}

// clip puts text on one line and, unless verbose, shortens it.
func clip(s string, verbose bool) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if !verbose && len(s) > 120 {
		return s[:120] + "…"
	}
	return s
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "agentctl:", err)
	os.Exit(1)
}
