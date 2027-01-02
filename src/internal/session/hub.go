package session

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"
)

var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ErrNotFound is returned for a session that does not exist.
var ErrNotFound = errors.New("no such session")

// ErrExists is returned when creating a session whose id is taken.
var ErrExists = errors.New("session already exists")

// ValidID reports whether id can name a session.
func ValidID(id string) bool {
	return validID.MatchString(id)
}

// Hub holds the agent's sessions.
type Hub struct {
	agent *Agent
	store *Store // nil: sessions are not saved

	mu       sync.Mutex
	sessions map[string]*Session
}

// NewHub returns an empty hub. With a store, new sessions are saved to it.
func NewHub(a *Agent, store *Store) *Hub {
	return &Hub{agent: a, store: store, sessions: map[string]*Session{}}
}

// Restore loads every saved session and starts it. A session that cannot
// be loaded is skipped and reported; its files are left alone.
func (h *Hub) Restore() (loaded int, errs []error) {
	if h.store == nil {
		return 0, nil
	}
	ids, err := h.store.List()
	if err != nil {
		return 0, []error{err}
	}
	for _, id := range ids {
		s, err := h.restore(id)
		if err != nil {
			errs = append(errs, fmt.Errorf("session %s: %w", id, err))
			continue
		}
		h.mu.Lock()
		h.sessions[id] = s
		h.mu.Unlock()
		loaded++
	}
	return loaded, errs
}

// restore loads one saved session and starts its worker.
func (h *Hub) restore(id string) (*Session, error) {
	disk, history, events, err := h.store.load(id)
	if err != nil {
		return nil, err
	}

	// The session's model may have been removed from the config since.
	savedModel := disk.meta.Model
	model := savedModel
	if _, err := h.agent.Models.Get(model); err != nil {
		model = h.agent.Models.Default()
	}

	s := newSession(id, h.agent, model, disk)
	// The system prompt and tools may have changed since; see withoutOpaque.
	s.history = withoutOpaque(history)
	s.Log.restore(events)
	s.repairHistory()

	if model != savedModel {
		note := "the session's model " + savedModel + " is no longer configured"
		s.emit(Event{Type: EvModel, Model: model, Text: note})
		s.reportSaveError(disk.setModel(model))
	}

	go s.work()
	return s, nil
}

// Get returns the session with this id. If there is none and create is
// set, it creates one using model ("" for the agent's default).
func (h *Hub) Get(id string, create bool, model string) (*Session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if s, ok := h.sessions[id]; ok {
		return s, nil
	}
	if !create {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	return h.create(id, model)
}

// create makes a new session, saved if the hub has a store, starts its
// worker and adds it to the hub. The caller holds h.mu.
func (h *Hub) create(id, model string) (*Session, error) {
	if !validID.MatchString(id) {
		return nil, fmt.Errorf("invalid session id %q", id)
	}
	if model == "" {
		model = h.agent.Models.Default()
	}
	if _, err := h.agent.Models.Get(model); err != nil {
		return nil, err
	}

	var st storage = memoryOnly{}
	if h.store != nil {
		disk, err := h.store.create(id, model)
		if err != nil {
			return nil, fmt.Errorf("save session: %w", err)
		}
		st = disk
	}

	s := newSession(id, h.agent, model, st)
	go s.work()
	h.sessions[id] = s
	return s, nil
}

// Create starts a new session. id "" picks a random one; model "" uses the
// agent's default.
func (h *Hub) Create(id, model string) (*Session, error) {
	if id == "" {
		b := make([]byte, 8)
		rand.Read(b)
		id = "s_" + hex.EncodeToString(b)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if _, taken := h.sessions[id]; taken {
		return nil, fmt.Errorf("%w: %q", ErrExists, id)
	}
	return h.create(id, model)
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
