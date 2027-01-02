package session

import (
	"errors"
	"fmt"
)

// Input is something a client sends to a session.
//
// Type "message" carries Text and a Mode:
//   - steer (the default): handed to the model at its next checkpoint,
//     after the current model call or tool calls, without stopping its work.
//   - interrupt: stop the current work now, then handle this message.
//   - queue: wait until the current turn is over, then start a turn of its own.
//
// Model, if set, names one of the agent's models. The session switches to
// it when the message is handed to the model, and stays on it until another
// message names a different one.
//
// Type "interrupt" stops the current work and carries no text.
type Input struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"` // the client's id for the message, echoed in the ack
	Text  string `json:"text,omitempty"`
	Mode  string `json:"mode,omitempty"`
	Model string `json:"model,omitempty"`
}

// Input types.
const (
	InputMessage   = "message"
	InputInterrupt = "interrupt"
)

// Message modes.
const (
	ModeSteer     = "steer"
	ModeInterrupt = "interrupt"
	ModeQueue     = "queue"
)

// userMessage is a client message that has not reached the model yet.
type userMessage struct {
	text  string
	mode  string
	model string // switch to this model first; "" keeps the current one
}

// Submit hands a client input to the session and returns the ack event,
// which is also added to the log. It never waits for the model.
func (s *Session) Submit(in Input) (Event, error) {
	switch in.Type {
	case InputInterrupt:
		return s.submitInterrupt(in)
	case InputMessage:
		return s.submitMessage(in)
	default:
		return Event{}, fmt.Errorf("unknown input type %q (want message or interrupt)", in.Type)
	}
}

func (s *Session) submitInterrupt(in Input) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Event{}, fmt.Errorf("%w: it was closed", ErrNotFound)
	}

	reason := "idle"
	if s.working && s.cancel != nil {
		s.cancel()
		reason = "interrupting"
	}
	return s.Log.Append(Event{Type: EvAck, ID: in.ID, Reason: reason}), nil
}

func (s *Session) submitMessage(in Input) (Event, error) {
	if in.Text == "" {
		return Event{}, errors.New("message text is empty")
	}
	if in.Model != "" {
		if _, err := s.agent.Models.Get(in.Model); err != nil {
			return Event{}, err
		}
	}
	mode := in.Mode
	switch mode {
	case "":
		mode = ModeSteer
	case ModeSteer, ModeInterrupt, ModeQueue:
	default:
		return Event{}, fmt.Errorf("unknown mode %q (want steer, interrupt or queue)", mode)
	}
	msg := userMessage{text: in.Text, mode: mode, model: in.Model}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Event{}, fmt.Errorf("%w: it was closed", ErrNotFound)
	}

	// reason tells the client what will happen to the message.
	var reason string
	switch {
	case !s.working:
		// Idle: whatever the mode, the message starts a turn now.
		s.waiting = append(s.waiting, msg)
		reason = "starting"

	case mode == ModeSteer:
		s.waiting = append(s.waiting, msg)
		reason = "at_checkpoint"

	case mode == ModeInterrupt:
		// The worker sees the cancelled turn end, then starts a new turn
		// with this message.
		s.waiting = append(s.waiting, msg)
		if s.cancel != nil {
			s.cancel()
		}
		reason = "interrupting"

	case mode == ModeQueue:
		s.queued = append(s.queued, msg)
		reason = "queued"
	}

	s.wakeWorker()
	return s.Log.Append(Event{Type: EvAck, ID: in.ID, Text: in.Text, Reason: reason, Model: in.Model}), nil
}

// wakeWorker tells the worker there is input. It never blocks: if a
// wake-up is already pending, one is enough.
func (s *Session) wakeWorker() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// takeWaiting removes and returns the messages waiting for the model. If
// any of them names a model, the session switches to it. Only the worker
// calls it.
func (s *Session) takeWaiting() []userMessage {
	s.mu.Lock()
	defer s.mu.Unlock()

	msgs := s.waiting
	s.waiting = nil
	for _, m := range msgs {
		if m.model != "" && m.model != s.model {
			s.switchModel(m.model)
			if len(s.agent.DelegateTo) > 0 {
				// The new model may have other tools; see withoutOpaque.
				s.history = withoutOpaque(s.history)
			}
		}
	}
	return msgs
}

// switchModel changes the session's model. The caller holds s.mu.
func (s *Session) switchModel(name string) {
	s.model = name
	s.Log.Append(Event{Type: EvModel, Model: name})
	s.reportSaveError(s.storage.setModel(name))
}
