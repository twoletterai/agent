package session

import (
	"encoding/json"
	"sort"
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
//
// It holds between max and 2*max events. When it reaches 2*max it
// compacts: in finished turns, each run of text_delta events becomes one
// event carrying the whole text (with the seq of the last delta), then
// only the newest max events are kept. Seqs therefore have gaps, and a
// client resuming from a seq older than the oldest kept event gets what
// is left; it can tell by the first seq being greater than since+1.
type Log struct {
	mu     sync.Mutex
	events []Event
	next   int64
	max    int
	subs   map[chan Event]struct{}
	saver  eventSaver  // may be nil
	failed func(error) // called when saving fails; must not call back into the log
}

// eventSaver keeps a copy of the log, on disk.
type eventSaver interface {
	appendEvent(Event) error
	// replaceEvents swaps the saved copy for events after a compaction.
	replaceEvents([]Event) error
}

// NewLog keeps at least the newest max events, and at most 2*max.
func NewLog(max int) *Log {
	if max < 1 {
		max = 1
	}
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
	var err error
	if l.saver != nil {
		err = l.saver.appendEvent(e)
	}
	l.events = append(l.events, e)
	if len(l.events) >= 2*l.max {
		l.events = compact(l.events, l.max)
		if l.saver != nil && err == nil {
			err = l.saver.replaceEvents(l.events)
		}
	}
	if err != nil && l.failed != nil {
		l.failed(err)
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

// compact merges text deltas in finished turns and keeps the newest max
// events. It returns a new slice, so callers holding the old one are safe.
func compact(events []Event, max int) []Event {
	// Events after the last turn_end belong to a turn still running: a
	// client may be part way through its deltas, so leave them alone.
	done := 0
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == EvTurnEnd {
			done = i + 1
			break
		}
	}
	out := make([]Event, 0, len(events))
	for i, e := range events {
		if i < done && e.Type == EvTextDelta && len(out) > 0 && out[len(out)-1].Type == EvTextDelta {
			prev := &out[len(out)-1]
			prev.Text += e.Text
			prev.Seq, prev.Time = e.Seq, e.Time
			continue
		}
		out = append(out, e)
	}
	if len(out) > max {
		out = append([]Event(nil), out[len(out)-max:]...)
	}
	return out
}

// restore loads saved events (oldest first) and continues numbering after
// the last one.
func (l *Log) restore(events []Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(events) >= 2*l.max {
		events = compact(events, l.max)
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
	i := sort.Search(len(l.events), func(i int) bool { return l.events[i].Seq > seq })
	if i == len(l.events) {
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
