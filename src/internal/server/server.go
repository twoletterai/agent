// Package server exposes sessions over HTTP and WebSocket.
//
//	GET  /healthz
//	GET  /v1/tools                        names and descriptions of the model's tools
//	GET  /v1/models                       the models clients may choose from
//	GET  /v1/sessions                     list sessions -> [{"id", "model"}]
//	POST /v1/sessions                     create a session; body {"model": ...} optional -> {"id", "model"}
//	DELETE /v1/sessions/{id}              stop a session and delete its saved history
//	GET  /v1/sessions/{id}/ws?since=N     WebSocket: send Inputs, receive Events (websocket.go)
//	                                      (&model=NAME picks the model of a new session)
//	POST /v1/sessions/{id}/input          send one Input -> its ack Event
//	GET  /v1/sessions/{id}/events?since=N events after seq N
//
// Every route but /healthz needs "Authorization: Bearer <token>" (or
// ?token= for browser WebSockets, which cannot set headers) when a token is
// configured.
package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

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
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /v1/tools", s.requireToken(s.listTools))
	mux.HandleFunc("GET /v1/models", s.requireToken(s.listModels))
	mux.HandleFunc("GET /v1/sessions", s.requireToken(s.listSessions))
	mux.HandleFunc("POST /v1/sessions", s.requireToken(s.createSession))
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.requireToken(s.deleteSession))
	mux.HandleFunc("GET /v1/sessions/{id}/ws", s.requireToken(s.websocket))
	mux.HandleFunc("POST /v1/sessions/{id}/input", s.requireToken(s.input))
	mux.HandleFunc("GET /v1/sessions/{id}/events", s.requireToken(s.events))
	return mux
}

// requireToken wraps a handler so it only runs for requests that carry
// the client token. With no token configured, every request passes.
func (s *Server) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Token != "" && !s.hasToken(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// hasToken checks the request's token, from the Authorization header or,
// for browser WebSockets (which cannot set headers), from ?token=. The
// comparison takes the same time whatever the token, so timing does not
// reveal how much of a guess was right.
func (s *Server) hasToken(r *http.Request) bool {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.Token)) == 1
}

func healthz(w http.ResponseWriter, r *http.Request) {
	w.Write([]byte("ok\n"))
}

func (s *Server) listTools(w http.ResponseWriter, r *http.Request) {
	type entry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	var out []entry
	for _, tool := range s.Tools.List() {
		out = append(out, entry{Name: tool.Name(), Description: tool.Description()})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"default": s.Models.Default(),
		"models":  s.Models.List(),
	})
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Hub.List())
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model string `json:"model"`
	}
	if r.ContentLength != 0 { // the body is optional
		if err := readJSON(w, r, 64*1024, &body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	sess, err := s.Hub.Create(body.Model)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": sess.ID, "model": sess.Model()})
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	err := s.Hub.Delete(r.PathValue("id"))
	switch {
	case errors.Is(err, session.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// input sends one input to a session, creating the session if needed.
func (s *Server) input(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Hub.Get(r.PathValue("id"), true, "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var in session.Input
	if err := readJSON(w, r, 1024*1024, &in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ack, err := sess.Submit(in)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusAccepted, ack)
}

// events returns a session's events after ?since=N.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Hub.Get(r.PathValue("id"), false, "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": sess.Log.Since(since(r))})
}

// readJSON decodes a request body of at most maxBytes into v.
func readJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes)).Decode(v); err != nil {
		return fmt.Errorf("bad JSON: %v", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// since reads ?since=N, the last event seq the client has seen. Missing
// or invalid means 0: send everything.
func since(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	return n
}
