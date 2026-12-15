package session

import (
	"encoding/json"
	"sync"
	"time"
)

// Event is one entry in a session's output stream. Every client of a
// session sees the same numbered events, so a client that reconnects can
// resume from the last seq it saw.
type Event struct {
	Seq  int64     `json:"seq"`
	Time time.Time `json:"time"`
	Type string    `json:"type"`

	ID        string          `json:"id,omitempty"`   // client message id, on ack
	Text      string          `json:"text,omitempty"` // text_delta, error, refusal
	Name      string          `json:"name,omitempty"` // tool name
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"` // tool_call
	IsError   bool            `json:"is_error,omitempty"`
	Reason    string          `json:"reason,omitempty"` // turn_end, ack
	Model     string          `json:"model,omitempty"`  // turn_start, model, ack
}

// Event types.
const (
	EvAck        = "ack"         // a client message was accepted; Reason says how it will be applied
	EvTurnStart  = "turn_start"  // the agent started working; Model says which model
	EvModel      = "model"       // the session switched to Model
	EvTextDelta  = "text_delta"  // streamed model text
	EvToolCall   = "tool_call"   // the model called a tool
	EvToolResult = "tool_result" // a tool finished
	EvSteered    = "steered"     // queued messages were handed to the model mid-turn
	EvTurnEnd    = "turn_end"    // Reason: done, interrupted, error, refusal, max_steps
	EvError      = "error"
)

// Log is an append-only, bounded event log with live subscribers.
type Log struct {
	mu     sync.Mutex
	events []Event
	next   int64
	max    int
	subs   map[chan Event]struct{}
	sink   func(Event) // saves each event; may be nil
}

// NewLog keeps at most max events in memory.
func NewLog(max int) *Log {
	return &Log{next: 1, max: max, subs: map[chan Event]struct{}{}}
}

// Append stamps e with the next seq and delivers it to subscribers. A
// subscriber that has fallen too far behind is dropped (its channel is
// closed); it can reconnect and resume with Since.
func (l *Log) Append(e Event) Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	e.Seq = l.next
	e.Time = time.Now().UTC()
	l.next++
	if l.sink != nil {
		l.sink(e)
	}
	l.events = append(l.events, e)
	if len(l.events) > l.max {
		l.events = append([]Event(nil), l.events[len(l.events)-l.max:]...)
	}
	for ch := range l.subs {
		select {
		case ch <- e:
		default:
			close(ch)
			delete(l.subs, ch)
		}
	}
	return e
}

// restore loads saved events (oldest first) and continues numbering after
// the last one.
func (l *Log) restore(events []Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(events) > l.max {
		events = events[len(events)-l.max:]
	}
	l.events = append([]Event(nil), events...)
	if n := len(events); n > 0 {
		l.next = events[n-1].Seq + 1
	}
}

// Since returns the retained events with seq greater than seq.
func (l *Log) Since(seq int64) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sinceLocked(seq)
}

func (l *Log) sinceLocked(seq int64) []Event {
	if len(l.events) == 0 {
		return nil
	}
	first := l.events[0].Seq
	i := int(seq - first + 1)
	if i < 0 {
		i = 0
	}
	if i >= len(l.events) {
		return nil
	}
	return append([]Event(nil), l.events[i:]...)
}

// Subscribe returns the events after seq and a channel of later ones, with
// no gap or overlap between them. Call cancel when done.
func (l *Log) Subscribe(seq int64) (backlog []Event, ch <-chan Event, cancel func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := make(chan Event, 1024)
	l.subs[c] = struct{}{}
	return l.sinceLocked(seq), c, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if _, ok := l.subs[c]; ok {
			delete(l.subs, c)
			close(c)
		}
	}
}
