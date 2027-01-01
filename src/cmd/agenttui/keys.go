package main

import (
	"errors"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/twoletterai/agent/src/pkg/protocol"
)

const helpText = `MODES
  Esc              normal mode
  i                write in the selected pane: a message, or a new session's name
  :                type a command
  Enter            send the message (insert or normal mode)
  Ctrl+J           new line in a message (also Shift+Enter or Alt+Enter)
  Ctrl+C           stop what the agent is doing

PANES
  <leader>w then an arrow or h j k l     go to the pane on that side
  <leader>w w                            go to the next pane
  Ctrl+W works like <leader>w. The leader is Space; change it with -leader.

READING (the session pane)
  j k              scroll a line; counts work, as in 5j
  Ctrl+D Ctrl+U    half a page, from any pane
  Ctrl+F Ctrl+B    a page, from any pane
  gg G             start, end
  /text  ?text     search down, search up; n next match, N the other way
  za               show or fold whole tool output

WRITING (the message pane, normal mode)
  h j k l w b e 0 ^ $ gg G               move
  i a I A o O                            insert
  x s D C S dd cc yy, d c y + a motion   edit
  p P u                                  paste, undo
  j k past the last or first line        messages sent before

SESSIONS (the left pane, on a wide enough screen)
  j k Enter        choose, open
  i                start a new one

COMMANDS
  :q               quit; the agent carries on with its work
  :w               send the message
  :stop            stop what the agent is doing
  :i text          stop, and do this instead
  :queue text      do this after the current work
  :e NAME          open a session, made if new (also :new NAME)
  :model NAME      use this model from the next message on
  :tools           list the agent's tools
  :noh             clear the search
  :help            this`

func (m *ui) key(msg tea.KeyPressMsg) tea.Cmd {
	k := msg.String()
	if k == "ctrl+c" {
		m.typed = ""
		m.vim.reset()
		if m.mode == modeCommand {
			m.mode = modeNormal
			return nil
		}
		if m.working {
			return m.stop()
		}
		m.notice = noticeMsg{text: "the agent is idle; type :q and press Enter to quit"}
		return nil
	}

	switch m.mode {
	case modeCommand:
		return m.commandKey(msg, k)
	case modeInsert:
		switch k {
		case "esc", "ctrl+[":
			m.leaveInsert()
			return nil
		case "enter":
			return m.send("", m.input.Value(), true)
		case "pgup":
			m.view.PageUp()
			return nil
		case "pgdown":
			m.view.PageDown()
			return nil
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return cmd
	}
	return m.normalKey(k)
}

func (m *ui) paste(msg tea.PasteMsg) tea.Cmd {
	var cmd tea.Cmd
	switch m.mode {
	case modeInsert:
		m.input, cmd = m.input.Update(msg)
	case modeCommand:
		m.commandLine, cmd = m.commandLine.Update(msg)
	default:
		m.notice = noticeMsg{text: "press i before pasting"}
	}
	return cmd
}

func (m *ui) normalKey(k string) tea.Cmd {
	if k == "esc" {
		m.typed, m.notice = "", noticeMsg{}
		m.vim.reset()
		if m.help {
			return m.showHelp(false)
		}
		return nil
	}

	// The rest of a command begun earlier.
	typed := m.typed
	m.typed = ""
	switch typed {
	case "<leader>":
		if k == "w" {
			m.typed = "<leader>w"
		}
		return nil
	case "<leader>w":
		m.move(strings.TrimPrefix(k, "ctrl+"))
		return nil
	case "z":
		switch k {
		case "a":
			m.open = !m.open
		case "R":
			m.open = true
		case "M":
			m.open = false
		}
		m.draw()
		return nil
	}

	if !m.vim.pending() {
		m.notice = noticeMsg{}
		switch k {
		case m.leader:
			m.typed = "<leader>"
			return nil
		case ":", "/", "?":
			return m.startCommand(k, "")
		case "n", "N":
			m.find(m.searchUp == (k == "N"))
			return nil
		case "z":
			m.typed = "z"
			return nil
		}
	}
	switch k {
	case "ctrl+w":
		m.vim.reset()
		m.typed = "<leader>w"
		return nil
	case "ctrl+d":
		m.view.HalfPageDown()
		return nil
	case "ctrl+u":
		m.view.HalfPageUp()
		return nil
	case "ctrl+f", "pgdown":
		m.view.PageDown()
		return nil
	case "ctrl+b", "pgup":
		m.view.PageUp()
		return nil
	}

	switch m.focus {
	case paneInput:
		return m.inputKey(k)
	case paneTranscript:
		return m.transcriptKey(k)
	}
	return m.sessionsKey(k)
}

// move selects the pane on one side of this one.
//
//	sessions | transcript
//	         | input
func (m *ui) move(k string) {
	m.vim.reset()
	switch k {
	case "left", "h":
		if m.sidebar() {
			m.focus = paneSessions
		}
	case "right", "l":
		if m.focus == paneSessions {
			m.focus = paneTranscript
		}
	case "up", "k":
		if m.focus == paneInput {
			m.focus = paneTranscript
		}
	case "down", "j":
		if m.focus == paneTranscript {
			m.focus = paneInput
		}
	case "w":
		m.focus = map[pane]pane{paneSessions: paneTranscript, paneTranscript: paneInput, paneInput: paneSessions}[m.focus]
		if m.focus == paneSessions && !m.sidebar() {
			m.focus = paneTranscript
		}
	}
}

// counted reads a count or g before a key, with the editor's own fields. It
// is for panes that have no text to edit.
func (m *ui) counted(k string) (key string, n int, ready bool) {
	v := &m.vim
	if len(k) == 1 && (k[0] >= '1' && k[0] <= '9' || k == "0" && v.count > 0) {
		v.count = min(v.count*10+int(k[0]-'0'), 9999)
		return "", 0, false
	}
	if k == "g" && v.prefix == 0 {
		v.prefix = 'g'
		return "", 0, false
	}
	if v.prefix == 'g' {
		k = "g" + k
	}
	n = max(v.count, 1)
	v.reset()
	return k, n, true
}

func (m *ui) transcriptKey(k string) tea.Cmd {
	k, n, ready := m.counted(k)
	if !ready {
		return nil
	}
	switch k {
	case "j", "down":
		m.view.ScrollDown(n)
	case "k", "up":
		m.view.ScrollUp(n)
	case "gg", "home":
		m.view.GotoTop()
	case "G", "end":
		m.view.GotoBottom()
	case "q":
		if m.help {
			return m.showHelp(false)
		}
	case "i", "a", "I", "A", "o", "O":
		// There is nothing to write here, so write a message.
		if m.help {
			m.showHelp(false)
		}
		m.focus = paneInput
		return m.inputKey(k)
	}
	return nil
}

func (m *ui) sessionsKey(k string) tea.Cmd {
	k, n, ready := m.counted(k)
	if !ready {
		return nil
	}
	last := max(len(m.sessions)-1, 0)
	switch k {
	case "j", "down":
		m.selected = min(m.selected+n, last)
	case "k", "up":
		m.selected = max(m.selected-n, 0)
	case "gg", "home":
		m.selected = 0
	case "G", "end":
		m.selected = last
	case "enter":
		if m.selected < len(m.sessions) {
			return m.openSession(m.sessions[m.selected].Session)
		}
	case "i", "a", "I", "A", "o", "O":
		return m.startCommand(":", "new ")
	}
	return nil
}

// inputKey is normal mode in the message pane.
func (m *ui) inputKey(k string) tea.Cmd {
	if k == "enter" {
		m.vim.reset()
		return m.send("", m.input.Value(), true)
	}
	text := m.input.Value()
	m.vim.set(text, m.cursor())
	if !m.vim.pending() {
		switch k {
		case "k", "up":
			if m.vim.lineStart(m.vim.pos) == 0 {
				m.recall(-1)
				return nil
			}
		case "j", "down":
			if m.vim.lineEnd(m.vim.pos) == len(m.vim.text) {
				m.recall(1)
				return nil
			}
		}
	}
	m.vim.insert = false
	m.vim.key(k)
	m.setInput(string(m.vim.text), m.vim.pos)
	if m.vim.insert {
		m.mode = modeInsert
	}
	return nil
}

// leaveInsert goes to normal mode, with the cursor a step back as in Vim.
func (m *ui) leaveInsert() {
	m.mode = modeNormal
	m.vim.insert = false
	m.vim.set(m.input.Value(), m.cursor())
	if m.vim.pos > m.vim.lineStart(m.vim.pos) {
		m.vim.pos--
	}
	m.setInput(string(m.vim.text), m.vim.pos)
}

// recall puts an earlier or later sent message in the input.
func (m *ui) recall(step int) {
	to := m.sentAt + step
	if to < 0 || to > len(m.sent) {
		return
	}
	if m.sentAt == len(m.sent) {
		m.draft = m.input.Value()
	}
	m.sentAt = to
	text := m.draft
	if to < len(m.sent) {
		text = m.sent[to]
	}
	m.setInput(text, 0)
}

// cursor is the input's cursor as a position in its text.
func (m *ui) cursor() int {
	pos := 0
	for i, line := range strings.Split(m.input.Value(), "\n") {
		if i == m.input.Line() {
			break
		}
		pos += len([]rune(line)) + 1
	}
	return pos + m.input.Column()
}

// setInput replaces the input's text if it differs, and moves its cursor.
func (m *ui) setInput(text string, pos int) {
	if text != m.input.Value() {
		m.input.SetValue(text)
	}
	before := string([]rune(text)[:pos])
	line := strings.Count(before, "\n")
	column := len([]rune(before[strings.LastIndex(before, "\n")+1:]))
	for m.input.Line() > line {
		m.input.CursorUp()
	}
	for m.input.Line() < line {
		m.input.CursorDown()
	}
	m.input.SetCursorColumn(column)
}

// send sends a message, which mode says how to handle if the agent is busy.
// fromInput says that it is the input's text, which is then cleared.
func (m *ui) send(mode, text string, fromInput bool) tea.Cmd {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if !m.online {
		m.notice = noticeMsg{"not sent: " + errOffline.Error(), true}
		return nil
	}
	if fromInput {
		m.input.Reset()
		m.vim = editor{register: m.vim.register, linewise: m.vim.linewise}
	}
	m.sent = append(m.sent, text)
	m.sentAt, m.draft = len(m.sent), ""
	m.view.GotoBottom()

	params := protocol.SendParams{Session: m.session, Text: text, Mode: mode, Model: m.next}
	m.next = ""
	return func() tea.Msg {
		return sentMsg{text, m.link.call(m.ctx, protocol.MethodSend, params, nil)}
	}
}

func (m *ui) stop() tea.Cmd {
	m.notice = noticeMsg{text: "stopping"}
	session := m.session
	return func() tea.Msg {
		var result protocol.SendResult
		err := m.link.call(m.ctx, protocol.MethodInterrupt, protocol.SessionParams{Session: session}, &result)
		switch {
		case err != nil:
			return noticeMsg{"stop: " + err.Error(), true}
		case result.Status == "idle":
			return noticeMsg{text: "the agent was already idle"}
		}
		return noticeMsg{}
	}
}

func (m *ui) listSessions() tea.Cmd {
	return func() tea.Msg {
		var result struct{ Sessions []protocol.Session }
		if err := m.link.call(m.ctx, protocol.MethodList, struct{}{}, &result); err != nil {
			return noticeMsg{"list sessions: " + err.Error(), true}
		}
		return sessionsMsg(result.Sessions)
	}
}

// openSession switches to a session, making it if there is none. name ""
// makes one with a random name.
func (m *ui) openSession(name string) tea.Cmd {
	if name == m.session {
		return nil
	}
	return func() tea.Msg {
		var created protocol.Session
		err := m.link.call(m.ctx, protocol.MethodCreate, protocol.CreateParams{Session: name}, &created)
		var refused *protocol.Error
		if errors.As(err, &refused) && refused.Code == protocol.CodeSessionExists {
			return openMsg{name}
		}
		if err != nil {
			return noticeMsg{"open session: " + err.Error(), true}
		}
		return openMsg{created.Session}
	}
}

func (m *ui) showHelp(on bool) tea.Cmd {
	if on && !m.help {
		m.beforeHelp = m.focus
	}
	m.help = on
	m.draw()
	if on {
		m.focus = paneTranscript
		m.view.GotoTop()
	} else {
		m.focus = m.beforeHelp
		m.view.GotoBottom()
	}
	return nil
}

// --- :, / and ? ----------------------------------------------------------------

func (m *ui) startCommand(prompt, text string) tea.Cmd {
	m.mode = modeCommand
	m.commandLine.Prompt = prompt
	m.commandLine.SetValue(text)
	m.commandLine.CursorEnd()
	return m.commandLine.Focus()
}

func (m *ui) commandKey(msg tea.KeyPressMsg, k string) tea.Cmd {
	switch {
	case k == "esc", k == "ctrl+[", k == "backspace" && m.commandLine.Value() == "":
		m.mode = modeNormal
		return nil
	case k == "enter":
		m.mode = modeNormal
		if prompt := m.commandLine.Prompt; prompt != ":" {
			if text := m.commandLine.Value(); text != "" {
				m.search = text
			}
			m.searchUp = prompt == "?"
			m.draw()
			m.find(!m.searchUp)
			return nil
		}
		return m.command(m.commandLine.Value())
	}
	var cmd tea.Cmd
	m.commandLine, cmd = m.commandLine.Update(msg)
	return cmd
}

func (m *ui) command(line string) tea.Cmd {
	name, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
	rest = strings.TrimSpace(rest)
	switch name {
	case "":
	case "q", "q!", "qa", "qa!", "quit":
		return tea.Quit
	case "w", "write":
		return m.send("", m.input.Value(), true)
	case "stop":
		return m.stop()
	case "i", "interrupt":
		return m.send("interrupt", rest, false)
	case "queue":
		return m.send("queue", rest, false)
	case "e", "edit":
		if rest == "" {
			m.notice = noticeMsg{"which session? :e NAME", true}
			return nil
		}
		return m.openSession(rest)
	case "new":
		return m.openSession(rest)
	case "model":
		names := strings.Join(m.info.Models, ", ")
		switch {
		case rest == "":
			m.notice = noticeMsg{text: "models: " + names}
		case !slices.Contains(m.info.Models, rest):
			m.notice = noticeMsg{"no model " + rest + "; there is " + names, true}
		default:
			m.next = rest
			m.notice = noticeMsg{text: "using " + rest + " from the next message on"}
		}
	case "tools":
		return func() tea.Msg {
			var result struct{ Tools []protocol.Tool }
			if err := m.link.call(m.ctx, protocol.MethodTools, struct{}{}, &result); err != nil {
				return noticeMsg{"list tools: " + err.Error(), true}
			}
			return toolsMsg(result.Tools)
		}
	case "noh", "nohlsearch":
		m.search = ""
		m.draw()
	case "h", "help":
		return m.showHelp(true)
	default:
		m.notice = noticeMsg{"not a command: " + name + " (see :help)", true}
	}
	return nil
}

// find goes to the next line with the search text, down or up, and round
// the end.
func (m *ui) find(down bool) {
	if m.search == "" {
		return
	}
	lines := strings.Split(m.view.GetContent(), "\n")
	step := 1
	if !down {
		step = -1
	}
	// The line found last is at the top of the view, unless the view could
	// not scroll that far.
	at := m.view.YOffset()
	if down && m.view.AtBottom() {
		at = -1
	}
	for range lines {
		at = (at + step + len(lines)) % len(lines)
		if matches(lines[at], m.search) {
			m.view.SetYOffset(at)
			return
		}
	}
	m.notice = noticeMsg{"not found: " + m.search, true}
}
