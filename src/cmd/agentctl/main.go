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
	"sync/atomic"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func main() {
	addr := flag.String("addr", "ws://127.0.0.1:7700", "agent address")
	id := flag.String("session", "main", "session id (created if new)")
	since := flag.Int64("since", 0, "replay events after this seq")
	verbose := flag.Bool("v", false, "show full tool inputs and results")
	model := flag.String("model", "", "model to use (default: the session's current model)")
	flag.Parse()

	u, err := url.Parse(*addr)
	if err != nil {
		fail(err)
	}
	u.Path = "/v1/sessions/" + url.PathEscape(*id) + "/ws"
	q := url.Values{"since": {strconv.FormatInt(*since, 10)}}
	if *model != "" {
		q.Set("model", *model)
	}
	u.RawQuery = q.Encode()

	hdr := http.Header{}
	if tok := os.Getenv("AGENT_TOKEN"); tok != "" {
		hdr.Set("Authorization", "Bearer "+tok)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		fail(err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(16 << 20)

	var lastSeq atomic.Int64
	go func() {
		defer cancel()
		for {
			var ev map[string]any
			if err := wsjson.Read(ctx, conn, &ev); err != nil {
				fmt.Fprintf(os.Stderr, "\n[disconnected: %v; resume with -since %d]\n", err, lastSeq.Load())
				return
			}
			if s, ok := ev["seq"].(float64); ok {
				lastSeq.Store(int64(s))
			}
			show(ev, *verbose)
		}
	}()

	in := bufio.NewScanner(os.Stdin)
	n := 0
	for in.Scan() {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			continue
		}
		n++
		msg := map[string]string{"type": "message", "id": "c" + strconv.Itoa(n), "mode": "steer", "text": line}
		switch {
		case strings.HasPrefix(line, "/model "):
			*model = strings.TrimSpace(line[7:])
			fmt.Fprintf(os.Stderr, "[next message will use model %s]\n", *model)
			continue
		case line == "/quit":
			conn.Close(websocket.StatusNormalClosure, "")
			return
		case line == "/stop":
			msg = map[string]string{"type": "interrupt", "id": msg["id"]}
		case strings.HasPrefix(line, "/i "):
			msg["mode"], msg["text"] = "interrupt", line[3:]
		case strings.HasPrefix(line, "/q "):
			msg["mode"], msg["text"] = "queue", line[3:]
		}
		if *model != "" && msg["type"] == "message" {
			msg["model"] = *model
		}
		if err := wsjson.Write(ctx, conn, msg); err != nil {
			fail(err)
		}
	}
}

func show(ev map[string]any, verbose bool) {
	s := func(k string) string { v, _ := ev[k].(string); return v }
	switch s("type") {
	case "hello":
		fmt.Fprintf(os.Stderr, "[connected to session %s, model %s; available: %v]\n", s("session"), s("model"), ev["models"])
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
		in, _ := json.Marshal(ev["input"])
		fmt.Fprintf(os.Stderr, "\n[tool %s %s]\n", s("name"), clip(string(in), verbose))
	case "tool_result":
		status := "ok"
		if ev["is_error"] == true {
			status = "error"
		}
		fmt.Fprintf(os.Stderr, "[%s %s: %s]\n", s("name"), status, clip(s("text"), verbose))
	case "steered":
		fmt.Fprintf(os.Stderr, "\n[handed %s to the agent]\n", s("text"))
	default:
		b, _ := json.Marshal(ev)
		fmt.Fprintf(os.Stderr, "[%s]\n", b)
	}
}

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
