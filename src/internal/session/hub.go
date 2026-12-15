package session

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"

	"github.com/twoletterai/agent/src/internal/llm"
)

var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ErrNotFound is returned for a session that does not exist.
var ErrNotFound = errors.New("no such session")

// Hub holds the agent's sessions.
type Hub struct {
	agent *Agent
	store *Store // nil: sessions live in memory only

	mu       sync.Mutex
	sessions map[string]*Session
}

// NewHub returns an empty hub. With a store, new sessions are saved to it.
func NewHub(a *Agent, store *Store) *Hub {
	return &Hub{agent: a, store: store, sessions: map[string]*Session{}}
}

// Restore loads every saved session. A session that cannot be loaded is
// skipped and reported; its files are left alone.
func (h *Hub) Restore() (loaded int, errs []error) {
	if h.store == nil {
		return 0, nil
	}
	ids, err := h.store.List()
	if err != nil {
		return 0, []error{err}
	}
	for _, id := range ids {
		f, history, events, err := h.store.load(id)
		if err != nil {
			errs = append(errs, fmt.Errorf("session %s: %w", id, err))
			continue
		}
		model := f.meta.Model
		if _, err := h.agent.Models.Get(model); err != nil {
			model = h.agent.Models.Default() // the model was removed from the config
		}
		s := newSession(id, h.agent, model)
		s.history = history
		s.Log.restore(events)
		s.attach(f)
		s.repairHistory()
		if model != f.meta.Model {
			s.emit(Event{Type: EvModel, Model: model, Text: "the session's model " + f.meta.Model + " is no longer configured"})
			f.setModel(model)
		}
		go s.run()

		h.mu.Lock()
		h.sessions[id] = s
		h.mu.Unlock()
		loaded++
	}
	return loaded, errs
}

// repairHistory answers tool calls left without results when the agent
// stopped mid-turn, so the next request to the model is valid.
func (s *Session) repairHistory() {
	n := len(s.history)
	if n == 0 || s.history[n-1].Role != llm.RoleAssistant {
		return
	}
	var results []llm.Block
	for _, b := range s.history[n-1].Blocks {
		if b.Type == llm.BlockToolUse {
			results = append(results, llm.Block{Type: llm.BlockToolResult, ToolUseID: b.ToolUseID, IsError: true,
				Text: "Not finished: the agent restarted while this tool was running. Run it again if it is still needed."})
		}
	}
	if len(results) > 0 {
		s.addMessage(llm.Message{Role: llm.RoleUser, Blocks: results})
		s.emit(Event{Type: EvTurnEnd, Reason: "restarted"})
	}
}

// Get returns a session, creating it if create is set. model is used only
// when the session is created ("" for the agent's default).
func (h *Hub) Get(id string, create bool, model string) (*Session, error) {
	if !validID.MatchString(id) {
		return nil, fmt.Errorf("invalid session id %q", id)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.sessions[id]; ok {
		return s, nil
	}
	if !create {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if model == "" {
		model = h.agent.Models.Default()
	}
	if _, err := h.agent.Models.Get(model); err != nil {
		return nil, err
	}
	s := newSession(id, h.agent, model)
	if h.store != nil {
		f, err := h.store.create(id, model)
		if err != nil {
			return nil, fmt.Errorf("save session: %w", err)
		}
		s.attach(f)
	}
	go s.run()
	h.sessions[id] = s
	return s, nil
}

// Create starts a session with a random id.
func (h *Hub) Create(model string) (*Session, error) {
	b := make([]byte, 8)
	rand.Read(b)
	return h.Get("s_"+hex.EncodeToString(b), true, model)
}

// Delete stops a session and removes it, from disk too.
func (h *Hub) Delete(id string) error {
	h.mu.Lock()
	s, ok := h.sessions[id]
	delete(h.sessions, id)
	h.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	s.Close()
	if h.store != nil {
		return h.store.Delete(id)
	}
	return nil
}

// Info describes a session.
type Info struct {
	ID    string `json:"id"`
	Model string `json:"model"`
}

// List describes all sessions, sorted by id.
func (h *Hub) List() []Info {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Info, 0, len(h.sessions))
	for id, s := range h.sessions {
		out = append(out, Info{ID: id, Model: s.Model()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Close stops every session. Saved sessions stay on disk.
func (h *Hub) Close() {
	h.mu.Lock()
	all := h.sessions
	h.sessions = map[string]*Session{}
	h.mu.Unlock()
	for _, s := range all {
		s.Close()
	}
}
