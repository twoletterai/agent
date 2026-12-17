package server

import (
	"context"
	"net/http"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/twoletterai/agent/src/internal/session"
)

// websocket connects a client to a session, creating the session if
// needed. Two things happen at once on the connection:
//
//   - readInputs passes each Input the client sends to the session. Inputs
//     can arrive at any time, even mid-turn; the session decides what to
//     do with them (see session.Input).
//   - this goroutine sends the client a hello, then the events after
//     ?since=N, then every new event as it happens.
//
// The connection closes when either side stops.
func (s *Server) websocket(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Hub.Get(r.PathValue("id"), true, r.URL.Query().Get("model"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// With no options, Accept rejects cross-origin browser connections,
	// so a web page the user visits cannot drive their agent.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(1024 * 1024)
	defer conn.CloseNow()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	inputErrors := make(chan string, 16)
	go func() {
		defer cancel() // the client hung up: stop sending too
		readInputs(ctx, conn, sess, inputErrors)
	}()

	s.sendEvents(ctx, conn, sess, since(r), inputErrors)
}

// readInputs reads Inputs from the client until the connection ends. An
// input the session rejects is reported on inputErrors, for this client
// only; if the client is not keeping up with those, they are dropped.
func readInputs(ctx context.Context, conn *websocket.Conn, sess *session.Session, inputErrors chan<- string) {
	for {
		var in session.Input
		if err := wsjson.Read(ctx, conn, &in); err != nil {
			return
		}
		if _, err := sess.Submit(in); err != nil {
			select {
			case inputErrors <- err.Error():
			default:
			}
		}
	}
}

// sendEvents writes to the client until ctx ends or a write fails.
func (s *Server) sendEvents(ctx context.Context, conn *websocket.Conn, sess *session.Session,
	since int64, inputErrors <-chan string) {

	backlog, live, unsubscribe := sess.Log.Subscribe(since)
	defer unsubscribe()

	hello := map[string]any{
		"type":    "hello",
		"session": sess.ID,
		"model":   sess.Model(),
		"models":  s.Models.Names(),
	}
	if err := wsjson.Write(ctx, conn, hello); err != nil {
		return
	}
	for _, event := range backlog {
		if err := wsjson.Write(ctx, conn, event); err != nil {
			return
		}
	}

	for {
		var message any
		select {
		case <-ctx.Done():
			conn.Close(websocket.StatusNormalClosure, "")
			return

		case text := <-inputErrors:
			message = map[string]any{"type": "input_error", "text": text}

		case event, ok := <-live:
			if !ok {
				// The log dropped this client for falling too far
				// behind. It can reconnect with since=<last seq it saw>.
				conn.Close(websocket.StatusTryAgainLater, "fell behind; reconnect with since")
				return
			}
			message = event
		}

		if err := wsjson.Write(ctx, conn, message); err != nil {
			return
		}
	}
}
