package session

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"sync"
)

var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Hub holds the agent's sessions.
type Hub struct {
	agent *Agent

	mu       sync.Mutex
	sessions map[string]*Session
}

// NewHub returns an empty hub.
func NewHub(a *Agent) *Hub { return &Hub{agent: a, sessions: map[string]*Session{}} }

// Get returns a session, creating it if create is set.
func (h *Hub) Get(id string, create bool) (*Session, error) {
	if !validID.MatchString(id) {
		return nil, fmt.Errorf("invalid session id %q", id)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.sessions[id]; ok {
		return s, nil
	}
	if !create {
		return nil, fmt.Errorf("no session %q", id)
	}
	s := New(id, h.agent)
	h.sessions[id] = s
	return s, nil
}

// Create starts a session with a random id.
func (h *Hub) Create() *Session {
	b := make([]byte, 8)
	rand.Read(b)
	s, _ := h.Get("s_"+hex.EncodeToString(b), true)
	return s
}

// List returns the ids of all sessions.
func (h *Hub) List() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.sessions))
	for id := range h.sessions {
		out = append(out, id)
	}
	return out
}

// Close stops every session.
func (h *Hub) Close() {
	h.mu.Lock()
	all := h.sessions
	h.sessions = map[string]*Session{}
	h.mu.Unlock()
	for _, s := range all {
		s.Close()
	}
}
