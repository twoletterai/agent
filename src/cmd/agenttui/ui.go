package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/twoletterai/agent/src/pkg/protocol"
)

type pane int

const (
	paneInput pane = iota
	paneTranscript
	paneSessions
)

type mode int

const (
	modeNormal  mode = iota
	modeInsert       // typing a message
	modeCommand      // typing a : command or a search
)

const (
	sidebarWidth   = 24
	minSidebarRoom = 80 // a narrower screen has no sessions pane
	maxInputLines  = 8
	redrawEvery    = 33 * time.Millisecond
)

var focusStyle = lipgloss.NewStyle().Foreground(lipgloss.Green)

// Messages the UI sends itself, as the result of a request or a timer.
type (
	noticeMsg struct {
		text string
		bad  bool
	}
	sentMsg struct { // a message was sent, or not
		text string
		err  error
	}
	sessionsMsg []protocol.Session
	openMsg     struct{ session string } // it exists: switch to it
	openedMsg   struct {
		attached protocol.Session
		err      error
	}
	toolsMsg  []protocol.Tool
	redrawMsg struct{}
	secondMsg struct{}
)

// ui is the whole screen.
type ui struct {
	ctx     context.Context
	link    *link
	leader  string
	exposed bool // the connection is not encrypted

	width, height int
	focus         pane
	mode          mode
	typed         string // keys of an unfinished command: <leader>, <leader>w, z or g

	// The connection and the agent.
	info    protocol.Info
	online  bool
	lost    string // what the status line says while offline
	session string
	model   string
	next    string // the model to use from the next message on
	working bool
	since   time.Time // when work began, by this computer's clock
	ticking bool

	// The panes.
	transcript  transcript
	view        viewport.Model
	stale       bool // the view needs the transcript's latest lines
	help        bool // the view shows the help instead
	beforeHelp  pane // the pane to go back to
	open        bool // whole tool output
	search      string
	searchUp    bool
	input       textarea.Model
	vim         editor
	sent        []string // messages sent, for k and j
	sentAt      int      // where in sent the input is; len(sent) is the draft
	draft       string
	sessions    []protocol.Session
	selected    int
	commandLine textinput.Model // its prompt is ":", "/" or "?"
	notice      noticeMsg
}

func newUI(ctx context.Context, l *link, session, leader string) *ui {
	input := textarea.New()
	input.Prompt = ""
	input.ShowLineNumbers = false
	input.CharLimit = 0
	input.DynamicHeight = true
	input.MinHeight, input.MaxHeight, input.MaxContentHeight = 1, maxInputLines, 100000
	input.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("ctrl+j", "shift+enter", "alt+enter"))
	plain := textarea.StyleState{Placeholder: dimStyle}
	input.SetStyles(textarea.Styles{Focused: plain, Blurred: plain})
	input.SetVirtualCursor(false)
	input.Focus()

	commandLine := textinput.New()
	commandLine.CharLimit = 0

	view := viewport.New()
	view.FillHeight = true
	return &ui{ctx: ctx, link: l, leader: leader, session: session, info: l.info,
		input: input, view: view, commandLine: commandLine}
}

func (m *ui) Init() tea.Cmd { return nil }

func (m *ui) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.KeyPressMsg:
		cmd = m.key(msg)
	case tea.PasteMsg:
		cmd = m.paste(msg)

	case onlineMsg:
		if m.lost != "" {
			m.notice = noticeMsg{text: "connected again"}
		}
		m.online, m.info, m.model, m.lost = true, msg.info, msg.attached.Model, ""
		cmd = m.listSessions()
	case offlineMsg:
		m.online, m.lost = false, "offline, retrying"
		if msg.fatal {
			m.lost = "offline"
		}
		m.notice = noticeMsg{msg.err.Error(), true}
	case closedMsg:
		if msg.session == m.session {
			m.working = false
			m.notice = noticeMsg{"this session was closed; :new NAME starts another", true}
		}
	case eventMsg:
		if msg.Session == m.session {
			cmd = m.event(msg.Event)
		}

	case noticeMsg:
		m.notice = msg
	case sentMsg:
		if msg.err != nil {
			m.notice = noticeMsg{"not sent: " + msg.err.Error(), true}
			if m.input.Value() == "" {
				m.setInput(msg.text, len([]rune(msg.text)))
			}
		}
	case sessionsMsg:
		m.sessions = msg
		m.selected = max(0, slices.IndexFunc(msg, func(s protocol.Session) bool { return s.Session == m.session }))
	case openMsg:
		// Changed here first, so that events of the old one are ignored.
		m.session, m.model, m.working, m.help = msg.session, "", false, false
		m.transcript = transcript{}
		m.notice = noticeMsg{}
		m.view.GotoTop()
		cmd = tea.Batch(m.redraw(), func() tea.Msg {
			attached, err := m.link.switchTo(m.ctx, msg.session)
			return openedMsg{attached, err}
		})
	case openedMsg:
		if msg.err != nil {
			m.notice = noticeMsg{"open session: " + msg.err.Error(), true}
		} else if msg.attached.Session == m.session {
			if m.model == "" {
				m.model = msg.attached.Model
			}
			cmd = m.listSessions()
		}
	case toolsMsg:
		lines := []string{"tools on " + m.info.Agent.Computer + ":"}
		for _, tool := range msg {
			about, _, _ := strings.Cut(tool.Description, ". ")
			lines = append(lines, "  "+tool.Name+"  "+about)
		}
		m.transcript.add(&entry{kind: kindNote, text: strings.Join(lines, "\n")})
		m.view.GotoBottom()
		cmd = m.redraw()

	case redrawMsg:
		m.stale = false
		m.draw()
	case secondMsg:
		m.ticking = false
		cmd = m.tick()
	}
	m.arrange()
	return m, cmd
}

// event adds an event to the transcript, and notes what it says of the agent.
func (m *ui) event(e event) tea.Cmd {
	switch e.Type {
	case "turn_start":
		m.working, m.since = true, time.Now()
		m.model = e.Model
	case "model":
		m.model = e.Model
	case "turn_end":
		m.working = false
	}
	m.transcript.apply(e)
	return tea.Batch(m.redraw(), m.tick())
}

// redraw draws the transcript soon. Many events can arrive at once, and
// drawing for each would be slow.
func (m *ui) redraw() tea.Cmd {
	if m.stale {
		return nil
	}
	m.stale = true
	return tea.Tick(redrawEvery, func(time.Time) tea.Msg { return redrawMsg{} })
}

// tick keeps the working time counting.
func (m *ui) tick() tea.Cmd {
	if !m.working || m.ticking {
		return nil
	}
	m.ticking = true
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return secondMsg{} })
}

func (m *ui) sidebar() bool { return m.width >= minSidebarRoom }

// arrange sizes the panes to the screen and to what they hold.
func (m *ui) arrange() {
	width := m.width
	if m.sidebar() {
		width -= sidebarWidth
	} else if m.focus == paneSessions {
		m.focus = paneTranscript
	}
	inner := max(width-2, 1)
	if m.input.Width() != inner {
		m.input.SetWidth(inner)
	}
	m.input.Placeholder = "press i to write, :help for keys"
	if m.mode == modeInsert {
		m.input.Placeholder = "Enter to send, Esc for normal mode"
	}
	m.commandLine.SetWidth(max(m.width-2, 1))

	// Two borders each, the status line and the command line.
	height := max(m.height-m.input.Height()-6, 1)
	if inner != m.view.Width() || height != m.view.Height() {
		bottom := m.view.AtBottom()
		m.view.SetWidth(inner)
		m.view.SetHeight(height)
		m.draw()
		if bottom {
			m.view.GotoBottom()
		}
	}
}

// draw puts the latest lines in the view, and stays at the end if it was
// there.
func (m *ui) draw() {
	bottom := m.view.AtBottom()
	lines := wrap(helpText, m.view.Width())
	if !m.help {
		m.transcript.layout(m.view.Width(), m.open)
		lines = m.transcript.lines()
	}
	if m.search != "" {
		for i, line := range lines {
			if matches(line, m.search) {
				lines[i] = matchStyle.Render(ansi.Strip(line))
			}
		}
	}
	m.view.SetContentLines(lines)
	if bottom && !m.help {
		m.view.GotoBottom()
	}
}

// matches ignores case unless the search has capitals, like Vim's smartcase.
func matches(line, search string) bool {
	line = ansi.Strip(line)
	if search == strings.ToLower(search) {
		line = strings.ToLower(line)
	}
	return strings.Contains(line, search)
}

func (m *ui) View() tea.View {
	if m.width < 20 || m.height < 9 {
		v := tea.NewView("window too small")
		v.AltScreen = true
		return v
	}
	width, left := m.width, 0
	if m.sidebar() {
		left = sidebarWidth
		width -= left
	}

	title := "session " + m.session
	if m.help {
		title = "help (q closes)"
	} else if !m.view.AtBottom() {
		title += fmt.Sprintf(" %d%%", int(m.view.ScrollPercent()*100))
	}
	top := m.frame(paneTranscript, title, strings.Split(m.view.View(), "\n"), width, m.view.Height())
	bottom := m.frame(paneInput, "message", strings.Split(m.input.View(), "\n"), width, m.input.Height())
	main := append(top, bottom...)
	if left > 0 {
		side := m.frame(paneSessions, "sessions", m.sessionLines(len(main)-2), left, len(main)-2)
		for i := range main {
			main[i] = side[i] + main[i]
		}
	}

	v := tea.NewView(strings.Join(append(main, m.status(), m.lastLine()), "\n"))
	v.AltScreen = true
	if m.focus == paneInput && m.mode != modeCommand {
		if cursor := m.input.Cursor(); cursor != nil {
			cursor.X += left + 1
			cursor.Y += len(top) + 1
			cursor.Shape = tea.CursorBlock
			if m.mode == modeInsert {
				cursor.Shape = tea.CursorBar
			}
			v.Cursor = cursor
		}
	}
	return v
}

// frame draws a border around a pane, green when it is selected.
func (m *ui) frame(p pane, title string, lines []string, width, height int) []string {
	style := dimStyle
	if m.focus == p {
		style = focusStyle
	}
	inner := width - 2
	title = ansi.Truncate(" "+title+" ", inner-1, "… ")
	out := []string{style.Render("╭─" + title + strings.Repeat("─", max(0, inner-1-ansi.StringWidth(title))) + "╮")}
	for i := range height {
		line := ""
		if i < len(lines) {
			line = ansi.Truncate(lines[i], inner, "")
		}
		pad := strings.Repeat(" ", max(0, inner-ansi.StringWidth(line)))
		out = append(out, style.Render("│")+line+pad+style.Render("│"))
	}
	return append(out, style.Render("╰"+strings.Repeat("─", inner)+"╯"))
}

func (m *ui) sessionLines(height int) []string {
	var lines []string
	for i, s := range m.sessions {
		mark := "  "
		if s.Session == m.session {
			mark = "● "
		}
		line := ansi.Truncate(mark+cleanLine(s.Session), sidebarWidth-2, "…")
		if i == m.selected && m.focus == paneSessions {
			line = matchStyle.Render(line)
		}
		lines = append(lines, line)
	}
	if m.selected >= height {
		lines = lines[m.selected-height+1:]
	}
	return lines
}

// status is the line under the panes: the mode, and who is being talked to.
func (m *ui) status() string {
	name := map[mode]string{modeNormal: "NORMAL", modeInsert: "INSERT", modeCommand: "COMMAND"}[m.mode]
	left := matchStyle.Render(" "+name+" ") + " " +
		cleanLine(m.info.Agent.Name+" on "+m.info.Agent.Computer) + dimStyle.Render(" · "+cleanLine(m.model))
	if m.next != "" && m.next != m.model {
		left += dimStyle.Render(" → " + cleanLine(m.next))
	}
	if m.exposed {
		left += errorStyle.Render(" · not encrypted")
	}

	right := focusStyle.Render("idle")
	switch {
	case !m.online && m.lost == "":
		right = dimStyle.Render("connecting")
	case !m.online:
		right = errorStyle.Render(m.lost)
	case m.working:
		right = toolStyle.Render("working " + time.Since(m.since).Round(time.Second).String())
	}
	left = ansi.Truncate(left, max(0, m.width-ansi.StringWidth(right)-1), "…")
	return left + strings.Repeat(" ", max(1, m.width-ansi.StringWidth(left)-ansi.StringWidth(right))) + right
}

// lastLine is the : command being typed, or else the latest notice.
func (m *ui) lastLine() string {
	if m.mode == modeCommand {
		return m.commandLine.View()
	}
	typed := m.typed
	if m.vim.pending() {
		typed += "…"
	}
	style := dimStyle
	if m.notice.bad {
		style = errorStyle
	}
	text := ansi.Truncate(cleanLine(m.notice.text), max(0, m.width-ansi.StringWidth(typed)-1), "…")
	gap := strings.Repeat(" ", max(0, m.width-ansi.StringWidth(text)-ansi.StringWidth(typed)))
	return style.Render(text) + gap + typed
}
