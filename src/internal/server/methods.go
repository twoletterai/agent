package server

import (
	"encoding/json"
	"errors"

	"github.com/coder/websocket"

	"github.com/twoletterai/agent/src/internal/session"
	"github.com/twoletterai/agent/src/pkg/protocol"
)

// call runs a method. after, if not nil, runs once the reply is sent.
func (c *conn) call(method string, params json.RawMessage) (result any, after func(), err error) {
	if method == protocol.MethodLogin {
		return c.login(params)
	}
	if !c.loggedIn {
		return nil, nil, &protocol.Error{
			Code: protocol.CodeUnauthenticated, Message: "log in first, with " + protocol.MethodLogin}
	}

	switch method {
	case protocol.MethodInfo:
		result, err = c.info(params)
	case protocol.MethodTools:
		result, err = c.listTools(params)
	case protocol.MethodList:
		result, err = c.listSessions(params)
	case protocol.MethodCreate:
		result, err = c.createSession(params)
	case protocol.MethodDelete:
		result, err = c.deleteSession(params)
	case protocol.MethodAttach:
		return c.attachSession(params)
	case protocol.MethodDetach:
		result, err = c.detachSession(params)
	case protocol.MethodSend:
		result, err = c.send(params)
	case protocol.MethodInterrupt:
		result, err = c.interrupt(params)
	case protocol.MethodSearch:
		result, err = c.searchHistory(params)
	default:
		err = &protocol.Error{Code: protocol.CodeMethodNotFound, Message: "unknown method " + method}
	}
	return result, nil, err
}

// login checks the client's token. A wrong one ends the connection.
func (c *conn) login(params json.RawMessage) (result any, after func(), err error) {
	var p protocol.LoginParams
	if err := decodeParams(params, &p); err != nil {
		return nil, nil, err
	}
	if !c.server.Token.Matches(p.Token) {
		c.server.Log.Warn("login refused", "client", c.from)
		hangUp := func() { c.ws.Close(websocket.StatusPolicyViolation, "login refused") }
		return nil, hangUp, &protocol.Error{Code: protocol.CodeUnauthenticated, Message: "login refused"}
	}
	c.loggedIn = true
	c.server.Log.Info("client logged in", "client", c.from)
	return c.agentInfo(), nil, nil
}

func invalidParams(message string) error {
	return &protocol.Error{Code: protocol.CodeInvalidParams, Message: message}
}

// errorCode picks the JSON-RPC code for an error.
func errorCode(err error) int {
	var rpcErr *protocol.Error
	switch {
	case errors.As(err, &rpcErr):
		return rpcErr.Code
	case errors.Is(err, session.ErrNotFound):
		return protocol.CodeSessionNotFound
	case errors.Is(err, session.ErrExists):
		return protocol.CodeSessionExists
	default:
		return protocol.CodeInternal
	}
}

type none struct{}

func (c *conn) info(params json.RawMessage) (any, error) {
	if err := decodeParams(params, &none{}); err != nil {
		return nil, err
	}
	return c.agentInfo(), nil
}

func (c *conn) agentInfo() protocol.Info {
	return protocol.Info{
		Agent:           c.server.Agent,
		ProtocolVersion: protocol.Version,
		DefaultModel:    c.server.Models.Default(),
		Models:          c.server.Models.Names(),
	}
}

func (c *conn) listTools(params json.RawMessage) (any, error) {
	if err := decodeParams(params, &none{}); err != nil {
		return nil, err
	}
	out := []protocol.Tool{}
	for _, tool := range c.server.Tools.List() {
		out = append(out, protocol.Tool{Name: tool.Name(), Description: tool.Description()})
	}
	return map[string]any{"tools": out}, nil
}

func (c *conn) listSessions(params json.RawMessage) (any, error) {
	if err := decodeParams(params, &none{}); err != nil {
		return nil, err
	}
	out := []protocol.Session{}
	for _, info := range c.server.Hub.List() {
		out = append(out, protocol.Session{Session: info.ID, Model: info.Model})
	}
	return map[string]any{"sessions": out}, nil
}

func (c *conn) createSession(params json.RawMessage) (any, error) {
	var p protocol.CreateParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if err := c.checkModel(p.Model); err != nil {
		return nil, err
	}
	if p.Session != "" && !session.ValidID(p.Session) {
		return nil, invalidParams("invalid session id")
	}
	sess, err := c.server.Hub.Create(p.Session, p.Model)
	if err != nil {
		return nil, err
	}
	return protocol.Session{Session: sess.ID, Model: sess.Model()}, nil
}

func (c *conn) deleteSession(params json.RawMessage) (any, error) {
	var p protocol.SessionParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if err := c.server.Hub.Delete(p.Session); err != nil {
		return nil, err
	}
	return none{}, nil
}

// attachSession starts the events once the reply is out, so the client
// always sees the reply first.
func (c *conn) attachSession(params json.RawMessage) (any, func(), error) {
	var p protocol.AttachParams
	if err := decodeParams(params, &p); err != nil {
		return nil, nil, err
	}
	if !session.ValidID(p.Session) {
		return nil, nil, invalidParams("invalid session id")
	}
	if p.Since < 0 {
		return nil, nil, invalidParams("since must not be negative")
	}
	if err := c.checkModel(p.Model); err != nil {
		return nil, nil, err
	}
	sess, err := c.server.Hub.Get(p.Session, p.Create, p.Model)
	if err != nil {
		return nil, nil, err
	}
	after := func() { c.attach(sess, p.Since) }
	return protocol.Session{Session: sess.ID, Model: sess.Model()}, after, nil
}

func (c *conn) detachSession(params json.RawMessage) (any, error) {
	var p protocol.SessionParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	c.detach(p.Session)
	return none{}, nil
}

func (c *conn) send(params json.RawMessage) (any, error) {
	var p protocol.SendParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	return c.submit(p.Session, session.Input{
		Type:  session.InputMessage,
		ID:    p.MessageID,
		Text:  p.Text,
		Mode:  p.Mode,
		Model: p.Model,
	})
}

func (c *conn) interrupt(params json.RawMessage) (any, error) {
	var p protocol.SessionParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	return c.submit(p.Session, session.Input{Type: session.InputInterrupt})
}

func (c *conn) searchHistory(params json.RawMessage) (any, error) {
	var p protocol.SearchParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	matches, more, err := c.server.Hub.Search(c.ctx, session.Query{Text: p.Text, Session: p.Session, Limit: p.Limit})
	if errors.Is(err, session.ErrBadQuery) {
		return nil, invalidParams(err.Error())
	}
	if err != nil {
		return nil, err
	}
	result := protocol.SearchResult{Matches: []protocol.SearchMatch{}, More: more}
	for _, m := range matches {
		result.Matches = append(result.Matches, protocol.SearchMatch(m))
	}
	return result, nil
}

// submit passes an input to a session that exists.
func (c *conn) submit(id string, in session.Input) (any, error) {
	sess, err := c.server.Hub.Get(id, false, "")
	if err != nil {
		return nil, err
	}
	ack, err := sess.Submit(in)
	if errors.Is(err, session.ErrNotFound) {
		return nil, err
	}
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	return protocol.SendResult{Status: ack.Reason, Seq: ack.Seq}, nil
}

// checkModel reports a model name the agent does not have. "" is fine.
func (c *conn) checkModel(name string) error {
	if name == "" {
		return nil
	}
	if _, err := c.server.Models.Get(name); err != nil {
		return invalidParams(err.Error())
	}
	return nil
}
