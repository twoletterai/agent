// Package session runs conversations with a model.
//
// A Session is one conversation. Clients send it Inputs at any time, even
// while it is working, and read what it does from its event Log.
//
// How a session works:
//
//   - Submit (input.go) accepts a client message and puts it in a waiting
//     list, then wakes the worker. It never waits for the model.
//   - The worker (turn.go) runs one turn at a time. A turn is a loop of
//     steps: call the model, run the tools it asked for, then hand over
//     any messages that arrived meanwhile. It ends when the model stops
//     asking for tools and nothing new is waiting.
//   - The history (history.go) is the conversation sent to the model.
//     Only the worker changes it.
//   - With a Store (store.go), the history and the event log are also
//     written to disk, so the session survives a restart.
//
// The files of this package:
//
//	session.go  the Session type, creating and closing one
//	input.go    what clients send: Submit and the waiting messages
//	turn.go     the worker: turns, steps, tool calls
//	context.go  summarising older messages when the context fills up
//	delegate.go handing a task to another model
//	history.go  the conversation sent to the model
//	log.go      the event log clients read and replay
//	store.go    saving sessions to disk
//	hub.go      all of an agent's sessions, by id
package session

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

// Agent holds what all sessions share: the models, the tools and the
// settings.
type Agent struct {
	Models *llm.Models
	Tools  *tools.Registry

	// DelegateTo names the models others may hand tasks to. See
	// DelegateTool.
	DelegateTo []string

	// MaxSteps caps the model calls in one turn, and in one delegated task.
	MaxSteps int

	// MaxEvents is how many events each session keeps for clients to
	// replay. 0 means 10000. See Log.
	MaxEvents int

	// System builds the system prompt. It is called once per session, so
	// the prompt stays the same for all of that session's requests.
	System func() string
}

// Session is one conversation.
type Session struct {
	ID  string
	Log *Log

	agent  *Agent
	system string // the system prompt, fixed when the session starts

	// storage saves the session. It is memoryOnly{} when sessions are
	// not saved to disk.
	storage storage

	// saveFailed is set after the first failed save, so a full disk
	// reports one error instead of one per event.
	saveFailed atomic.Bool

	// history is the conversation. Only the worker goroutine touches it
	// (and Hub.Restore, before the worker starts), so it has no lock.
	history []llm.Message
	size    size // how large history is; see context.go

	// mu guards the fields below, which Submit and the worker share.
	mu      sync.Mutex
	model   string             // name of the model in use
	working bool               // a turn is running
	cancel  context.CancelFunc // stops the running turn; nil when idle
	waiting []userMessage      // for the running turn's next checkpoint, or the next turn
	queued  []userMessage      // each starts its own turn later
	closed  bool

	wake chan struct{} // tells the worker there is input
	stop chan struct{} // closed by Close
	done chan struct{} // closed when the worker exits
}

// New creates a session that lives in memory only and starts its worker.
// model names one of the agent's models; "" means the default.
func New(id string, a *Agent, model string) (*Session, error) {
	if model == "" {
		model = a.Models.Default()
	}
	if _, err := a.Models.Get(model); err != nil {
		return nil, err
	}
	s := newSession(id, a, model, memoryOnly{})
	go s.work()
	return s, nil
}

// newSession builds a session without starting its worker.
func newSession(id string, a *Agent, model string, st storage) *Session {
	maxEvents := a.MaxEvents
	if maxEvents <= 0 {
		maxEvents = 10000
	}
	log := NewLog(maxEvents)
	log.saver = st
	s := &Session{
		ID:      id,
		Log:     log,
		agent:   a,
		system:  a.System(),
		storage: st,
		model:   model,
		wake:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	log.onSaveError = s.reportSaveError
	return s
}

// Model returns the name of the model the session is using.
func (s *Session) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

// Close stops the running turn and the worker, and closes the session's
// files. Saved sessions stay on disk.
func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()

	close(s.stop)
	<-s.done
	s.Log.Close()
	s.storage.close()
}

// reportSaveError tells clients that saving failed, once per session. The
// session carries on in memory.
//
// It may be called while the log's lock is held, so it adds the event
// from a new goroutine.
func (s *Session) reportSaveError(err error) {
	if err == nil || !s.saveFailed.CompareAndSwap(false, true) {
		return
	}
	msg := "could not save this session to disk; it continues in memory only: " + err.Error()
	go s.emit(Event{Type: EvError, Text: msg})
}

// emit adds an event to the log.
func (s *Session) emit(e Event) {
	s.Log.Append(e)
}
