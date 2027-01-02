// Package server is the agent's API: JSON-RPC 2.0 over WebSocket.
// docs/protocol.md describes it. A connection can do nothing until it
// logs in.
//
//	server.go   accepting connections
//	conn.go     one connection: reading requests, writing replies and events
//	methods.go  what each method does
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/twoletterai/agent/src/internal/auth"
	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/session"
	"github.com/twoletterai/agent/src/internal/tools"
	"github.com/twoletterai/agent/src/pkg/protocol"
)

// Server connects clients to sessions.
type Server struct {
	Agent  protocol.Agent
	Hub    *session.Hub
	Tools  *tools.Registry
	Models *llm.Models
	Token  auth.Token
	Log    *slog.Logger
}

// Serve accepts connections until ctx ends, which also ends them.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	srv := &http.Server{
		Handler:           http.HandlerFunc(s.connect),
		ReadHeaderTimeout: 10 * time.Second,
		// Close leaves WebSockets alone; ending their context ends them.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() { srv.Close() })
	defer stop()

	err := srv.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// connect upgrades a request to a WebSocket and serves it until either
// side hangs up. The path does not matter.
func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	// With no options, Accept rejects connections from web pages served
	// by another host.
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has sent the error
	}
	ws.SetReadLimit(maxMessageBytes)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &conn{server: s, ws: ws, ctx: ctx, from: r.RemoteAddr, attached: map[string]*attachment{}}
	c.serve()
	c.detachAll()
}
