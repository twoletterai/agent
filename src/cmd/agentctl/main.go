// Command agentctl is a small terminal client for the agent. It connects
// over WebSocket, prints the session's events as they stream, and sends what
// you type, including while the agent is working.
//
//	text          send a message (steer: handled at the next checkpoint)
//	/i text       interrupt and handle this instead
//	/q text       queue for after the current turn
//	/stop         interrupt without a new message
//	/model NAME   use this model from your next message on
//	/quit         exit
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// input is a message to the agent; see session.Input.
type input struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Text  string `json:"text,omitempty"`
	Mode  string `json:"mode,omitempty"`
	Model string `json:"model,omitempty"`
}

func main() {
	addr := flag.String("addr", "ws://127.0.0.1:7700", "agent address")
	sessionID := flag.String("session", "main", "session id (created if new)")
	since := flag.Int64("since", 0, "replay events after this seq")
	verbose := flag.Bool("v", false, "show full tool inputs and results")
	model := flag.String("model", "", "model to use (default: the session's current model)")
	flag.Parse()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	conn, err := connect(ctx, *addr, *sessionID, *since, *model)
	if err != nil {
		fail(err)
	}
	defer conn.CloseNow()

	go func() {
		defer cancel()
		printEvents(ctx, conn, *verbose)
	}()

	sendTypedLines(ctx, conn, *model)
}

// connect opens the session's WebSocket. The token, if any, comes from
// $AGENT_TOKEN.
func connect(ctx context.Context, addr, sessionID string, since int64, model string) (
	*websocket.Conn, error) {

	u, err := url.Parse(addr)
	if err != nil {
		return nil, err
	}
	u.Path = "/v1/sessions/" + url.PathEscape(sessionID) + "/ws"
	query := url.Values{"since": {strconv.FormatInt(since, 10)}}
	if model != "" {
		query.Set("model", model)
	}
	u.RawQuery = query.Encode()

	header := http.Header{}
	if token := os.Getenv("AGENT_TOKEN"); token != "" {
		header.Set("Authorization", "Bearer "+token)
	}

	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(16 * 1024 * 1024)
	return conn, nil
}

// printEvents prints events until the connection ends, then says how to
// resume where it left off.
func printEvents(ctx context.Context, conn *websocket.Conn, verbose bool) {
	var lastSeq int64
	for {
		var event map[string]any
		if err := wsjson.Read(ctx, conn, &event); err != nil {
			fmt.Fprintf(os.Stderr, "\n[disconnected: %v; resume with -since %d]\n", err, lastSeq)
			return
		}
		if seq, ok := event["seq"].(float64); ok {
			lastSeq = int64(seq)
		}
		show(event, verbose)
	}
}

// sendTypedLines reads lines from the terminal and sends each to the
// agent, until /quit or the end of input.
func sendTypedLines(ctx context.Context, conn *websocket.Conn, model string) {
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
		if line == "/quit" {
			conn.Close(websocket.StatusNormalClosure, "")
			return
		}

		count++
		msg := parseLine(line)
		msg.ID = "c" + strconv.Itoa(count)
		if msg.Type == "message" {
			msg.Model = model
		}
		if err := wsjson.Write(ctx, conn, msg); err != nil {
			fail(err)
		}
	}
}

// parseLine turns a typed line into an input: /stop, /i text, /q text,
// or plain text to steer.
func parseLine(line string) input {
	if line == "/stop" {
		return input{Type: "interrupt"}
	}
	if text, ok := strings.CutPrefix(line, "/i "); ok {
		return input{Type: "message", Mode: "interrupt", Text: text}
	}
	if text, ok := strings.CutPrefix(line, "/q "); ok {
		return input{Type: "message", Mode: "queue", Text: text}
	}
	return input{Type: "message", Mode: "steer", Text: line}
}

// show prints one event: the model's text on stdout, everything else on
// stderr in [brackets].
func show(event map[string]any, verbose bool) {
	s := func(key string) string {
		value, _ := event[key].(string)
		return value
	}
	switch s("type") {
	case "hello":
		fmt.Fprintf(os.Stderr, "[connected to session %s, model %s; available: %v]\n",
			s("session"), s("model"), event["models"])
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
		toolInput, _ := json.Marshal(event["input"])
		fmt.Fprintf(os.Stderr, "\n[tool %s %s]\n", s("name"), clip(string(toolInput), verbose))
	case "tool_result":
		status := "ok"
		if event["is_error"] == true {
			status = "error"
		}
		fmt.Fprintf(os.Stderr, "[%s %s: %s]\n", s("name"), status, clip(s("text"), verbose))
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
