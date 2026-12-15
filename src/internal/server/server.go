// Package server exposes sessions over HTTP and WebSocket.
//
//	GET  /healthz
//	GET  /v1/tools                        names and descriptions of the model's tools
//	GET  /v1/models                       the models clients may choose from
//	GET  /v1/sessions                     list sessions -> [{"id", "model"}]
//	POST /v1/sessions                     create a session; body {"model": ...} optional -> {"id", "model"}
//	DELETE /v1/sessions/{id}              stop a session and delete its saved history
//	GET  /v1/sessions/{id}/ws?since=N     WebSocket: send Inputs, receive Events
//	                                      (&model=NAME picks the model of a new session)
//	POST /v1/sessions/{id}/input          send one Input -> its ack Event
//	GET  /v1/sessions/{id}/events?since=N events after seq N
//
// Every route but /healthz needs "Authorization: Bearer <token>" (or
// ?token= for browser WebSockets, which cannot set headers) when a token is
// configured.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/session"
	"github.com/twoletterai/agent/src/internal/tools"
)

// Server routes requests to sessions.
type Server struct {
	Hub    *session.Hub
	Tools  *tools.Registry
	Models *llm.Models
	Token  string
	Log    *slog.Logger
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /v1/tools", s.auth(s.listTools))
	mux.HandleFunc("GET /v1/models", s.auth(s.listModels))
	mux.HandleFunc("GET /v1/sessions", s.auth(s.listSessions))
	mux.HandleFunc("POST /v1/sessions", s.auth(s.createSession))
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.auth(s.deleteSession))
	mux.HandleFunc("GET /v1/sessions/{id}/ws", s.auth(s.websocket))
	mux.HandleFunc("POST /v1/sessions/{id}/input", s.auth(s.input))
	mux.HandleFunc("GET /v1/sessions/{id}/events", s.auth(s.events))
	return mux
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if got == "" {
				got = r.URL.Query().Get("token")
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func since(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	return n
}

func (s *Server) listTools(w http.ResponseWriter, r *http.Request) {
	type entry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	var out []entry
	for _, t := range s.Tools.List() {
		out = append(out, entry{t.Name(), t.Description()})
	}
	writeJSON(w, 200, out)
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"default": s.Models.Default(), "models": s.Models.List()})
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Hub.List())
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	if err := s.Hub.Delete(r.PathValue("id")); err != nil {
		code := 500
		if errors.Is(err, session.ErrNotFound) {
			code = 404
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model string `json:"model"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
			http.Error(w, "bad JSON: "+err.Error(), 400)
			return
		}
	}
	sess, err := s.Hub.Create(body.Model)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	writeJSON(w, 201, map[string]string{"id": sess.ID, "model": sess.Model()})
}

func (s *Server) input(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Hub.Get(r.PathValue("id"), true, "")
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	var in session.Input
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		http.Error(w, "bad JSON: "+err.Error(), 400)
		return
	}
	ack, err := sess.Submit(in)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	writeJSON(w, 202, ack)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Hub.Get(r.PathValue("id"), false, "")
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	writeJSON(w, 200, map[string]any{"events": sess.Log.Since(since(r))})
}

// websocket streams a session's events to the client and feeds the
// client's inputs to the session, both at once. Inputs can arrive at any
// time; the session decides how to fold them in (see session.Input).
func (s *Server) websocket(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Hub.Get(r.PathValue("id"), true, r.URL.Query().Get("model"))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	// Default AcceptOptions reject cross-origin browser connections.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20)
	defer conn.CloseNow()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Reader: client inputs. Errors go back on this connection only.
	errs := make(chan string, 16)
	go func() {
		defer cancel()
		for {
			var in session.Input
			if err := wsjson.Read(ctx, conn, &in); err != nil {
				return
			}
			if _, err := sess.Submit(in); err != nil {
				select {
				case errs <- err.Error():
				default:
				}
			}
		}
	}()

	backlog, ch, unsubscribe := sess.Log.Subscribe(since(r))
	defer unsubscribe()

	if err := wsjson.Write(ctx, conn, map[string]any{"type": "hello", "session": sess.ID, "model": sess.Model(), "models": s.Models.Names()}); err != nil {
		return
	}
	for _, e := range backlog {
		if err := wsjson.Write(ctx, conn, e); err != nil {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			conn.Close(websocket.StatusNormalClosure, "")
			return
		case msg := <-errs:
			if err := wsjson.Write(ctx, conn, map[string]any{"type": "input_error", "text": msg}); err != nil {
				return
			}
		case e, ok := <-ch:
			if !ok {
				// Too slow to keep up: the client reconnects with since=<last seq>.
				conn.Close(websocket.StatusTryAgainLater, "fell behind; reconnect with since")
				return
			}
			if err := wsjson.Write(ctx, conn, e); err != nil {
				return
			}
		}
	}
}
