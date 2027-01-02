package session

import (
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// Event is one entry in a session's log. Every client of a session sees
// the same numbered events, so a client that reconnects can ask for the
// events after the last seq it saw.
type Event struct {
	Seq  int64     `json:"seq"`
	Time time.Time `json:"time"`
	Type string    `json:"type"`

	ID        string          `json:"id,omitempty"`   // ack: the client's message id
	Text      string          `json:"text,omitempty"` // ack (the user's message), text_delta, error, tool_result
	Name      string          `json:"name,omitempty"` // tool_call, tool_result: the tool's name
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"` // tool_call
	IsError   bool            `json:"is_error,omitempty"`
	Reason    string          `json:"reason,omitempty"` // turn_end, ack
	Model     string          `json:"model,omitempty"`  // turn_start, model, ack; tool_call, tool_result: set for a delegated task
}

// Event types.
const (
	EvAck        = "ack"         // a client message was accepted; Reason says what will happen to it
	EvTurnStart  = "turn_start"  // the agent started working; Model says which model
	EvModel      = "model"       // the session switched to Model
	EvTextDelta  = "text_delta"  // a piece of the model's streamed text
	EvToolCall   = "tool_call"   // the model called a tool
	EvToolResult = "tool_result" // a tool finished
	EvSteered    = "steered"     // waiting messages were handed to the model mid-turn
	EvTurnEnd    = "turn_end"    // Reason is one of the End* constants
	EvCompacted  = "compacted"   // older messages were summarised to make room
	EvError      = "error"
)

// Log is a session's events, with live subscribers.
//
// The log keeps at least the newest max events and at most 2*max. When it
// reaches 2*max it compacts (see compact), which drops old events. So a
// client that asks for events after a seq that is no longer kept gets the
// oldest events left; it can tell, because the first event's seq is more
// than since+1.
type Log struct {
	mu     sync.Mutex
	events []Event // oldest first
	next   int64   // the seq of the next event
	max    int
	subs   map[chan Event]struct{}
	closed bool

	// saver, if set, keeps a copy of the log on disk.
	saver eventSaver
	// onSaveError is called when saving fails. It is called with mu held,
	// so it must not use the log.
	onSaveError func(error)
}

// eventSaver is what the log needs to keep a copy of itself on disk.
type eventSaver interface {
	appendEvent(Event) error
	replaceEvents([]Event) error // after a compaction
}

// NewLog returns an empty log that keeps the newest max events.
func NewLog(max int) *Log {
	if max < 1 {
		max = 1
	}
	return &Log{next: 1, max: max, subs: map[chan Event]struct{}{}}
}

// Append gives e the next seq, saves it, and sends it to subscribers.
//
// A subscriber that has fallen too far behind is dropped (its channel is
// closed); it can reconnect and resume with Since.
func (l *Log) Append(e Event) Event {
	l.mu.Lock()
	defer l.mu.Unlock()

	e.Seq = l.next
	e.Time = time.Now().UTC()
	l.next++

	l.events = append(l.events, e)
	l.save(e)

	if len(l.events) >= 2*l.max {
		l.events = compact(l.events, l.max)
		l.saveAll()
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

func (l *Log) save(e Event) {
	if l.saver == nil {
		return
	}
	if err := l.saver.appendEvent(e); err != nil && l.onSaveError != nil {
		l.onSaveError(err)
	}
}

func (l *Log) saveAll() {
	if l.saver == nil {
		return
	}
	if err := l.saver.replaceEvents(l.events); err != nil && l.onSaveError != nil {
		l.onSaveError(err)
	}
}

// compact shrinks a log to at most max events, in two steps:
//
//  1. In turns that have finished, each run of text_delta events becomes
//     one event holding the whole text. It keeps the seq of the last
//     piece. Text of a turn still running is left alone, because a
//     client may be part way through reading it.
//  2. Only the newest max events are kept.
//
// It returns a new slice and leaves events unchanged.
func compact(events []Event, max int) []Event {
	// Events before this index belong to finished turns.
	finished := 0
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == EvTurnEnd {
			finished = i + 1
			break
		}
	}

	out := make([]Event, 0, len(events))
	for i, e := range events {
		mergeIntoPrevious := i < finished &&
			e.Type == EvTextDelta &&
			len(out) > 0 && out[len(out)-1].Type == EvTextDelta
		if mergeIntoPrevious {
			prev := &out[len(out)-1]
			prev.Text += e.Text
			prev.Seq = e.Seq
			prev.Time = e.Time
		} else {
			out = append(out, e)
		}
	}

	if len(out) > max {
		out = append([]Event(nil), out[len(out)-max:]...)
	}
	return out
}

// restore fills an empty log with saved events, oldest first. Numbering
// continues after the last one.
func (l *Log) restore(events []Event) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(events) >= 2*l.max {
		events = compact(events, l.max)
	}
	l.events = append([]Event(nil), events...)
	if len(events) > 0 {
		l.next = events[len(events)-1].Seq + 1
	}
}

// Since returns the kept events with a seq greater than seq.
func (l *Log) Since(seq int64) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.since(seq)
}

// since is Since for a caller that holds l.mu. Seqs are increasing but
// may have gaps (see compact), so it searches rather than computing an
// index.
func (l *Log) since(seq int64) []Event {
	i := sort.Search(len(l.events), func(i int) bool {
		return l.events[i].Seq > seq
	})
	if i == len(l.events) {
		return nil
	}
	return append([]Event(nil), l.events[i:]...)
}

// Subscribe returns the events after seq, and a channel that receives
// every later event. Nothing is missed or repeated between the two. Call
// cancel when done.
func (l *Log) Subscribe(seq int64) (backlog []Event, ch <-chan Event, cancel func()) {
	l.mu.Lock()
	defer l.mu.Unlock()

	c := make(chan Event, 1024)
	if l.closed {
		close(c)
		return l.since(seq), c, func() {}
	}
	l.subs[c] = struct{}{}
	cancel = func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if _, ok := l.subs[c]; ok {
			delete(l.subs, c)
			close(c)
		}
	}
	return l.since(seq), c, cancel
}

// Close ends every subscription, once its pending events are read. Later
// subscribers get the kept events and an already closed channel.
func (l *Log) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for ch := range l.subs {
		close(ch)
		delete(l.subs, ch)
	}
}

// Closed reports whether Close was called.
func (l *Log) Closed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}
