package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/tools"
)

func storeAgent(t *testing.T, gate tools.Tool, models ...*llm.Model) *Agent {
	reg := tools.NewRegistry()
	if gate != nil {
		reg.Add(gate)
	}
	return testAgent(reg, models...)
}

func TestSessionSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	gate := &gateTool{started: make(chan struct{}), release: make(chan struct{})}
	m := &fakeModel{responses: []*llm.Response{toolMsg("t1", "gate", `{}`), textMsg("done")}}
	a := storeAgent(t, gate,
		&llm.Model{ModelConfig: llm.ModelConfig{Name: "big"}, Provider: m},
		&llm.Model{ModelConfig: llm.ModelConfig{Name: "small"}, Provider: m})

	store, _ := OpenStore(dir)
	hub := NewHub(a, store)
	s, err := hub.Get("keep", true, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Submit(Input{Type: "message", Text: "start"})
	<-gate.started
	s.Submit(Input{Type: "message", Text: "and steer", Model: "small"})
	close(gate.release)
	waitFor(t, s, EvTurnEnd, "done")
	wantHistory := append([]llm.Message(nil), s.history...)
	lastSeq := s.Log.Since(0)[len(s.Log.Since(0))-1].Seq
	hub.Close()

	// A new hub, as after a restart.
	hub2 := NewHub(a, store)
	defer hub2.Close()
	n, errs := hub2.Restore()
	if n != 1 || len(errs) != 0 {
		t.Fatalf("restored %d, errors %v", n, errs)
	}
	s2, err := hub2.Get("keep", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s2.history, wantHistory) {
		a, _ := json.Marshal(s2.history)
		b, _ := json.Marshal(wantHistory)
		t.Fatalf("history differs:\n got %s\nwant %s", a, b)
	}
	if s2.Model() != "small" {
		t.Errorf("model %q, want small", s2.Model())
	}
	events := s2.Log.Since(0)
	if events[len(events)-1].Seq != lastSeq {
		t.Errorf("events end at %d, want %d", events[len(events)-1].Seq, lastSeq)
	}
	// Numbering continues, and the restored session keeps working.
	m.mu.Lock()
	m.responses = []*llm.Response{textMsg("again")}
	m.mu.Unlock()
	ack, _ := s2.Submit(Input{Type: "message", Text: "more"})
	if ack.Seq != lastSeq+1 {
		t.Errorf("ack seq %d, want %d", ack.Seq, lastSeq+1)
	}
	waitRequests(t, m, 3)
	if !strings.Contains(m.request(2), "and steer") {
		t.Error("restored history not sent to the model")
	}
}

func TestRestoreRepairsUnfinishedToolCall(t *testing.T) {
	store, _ := OpenStore(t.TempDir())
	f, _ := store.create("crashed", "fake")
	f.appendMessage(llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "go"}}})
	f.appendMessage(toolMsg("t1", "gate", `{}`).Message)
	f.close()

	a := storeAgent(t, nil, &llm.Model{ModelConfig: llm.ModelConfig{Name: "fake"}, Provider: &fakeModel{}})
	hub := NewHub(a, store)
	defer hub.Close()
	if _, errs := hub.Restore(); len(errs) > 0 {
		t.Fatal(errs)
	}
	s, _ := hub.Get("crashed", false, "")
	last := s.history[len(s.history)-1]
	if last.Role != llm.RoleUser || last.Blocks[0].Type != llm.BlockToolResult || last.Blocks[0].ToolUseID != "t1" || !last.Blocks[0].IsError {
		t.Fatalf("not repaired: %+v", last)
	}
}

func TestRestoreDropsCutOffLine(t *testing.T) {
	dir := t.TempDir()
	store, _ := OpenStore(dir)
	f, _ := store.create("cut", "fake")
	f.appendMessage(llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "kept"}}})
	f.close()
	path := filepath.Join(dir, "cut", "history.jsonl")
	file, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	file.WriteString(`{"append":{"role":"assist`) // a crash mid-write
	file.Close()

	a := storeAgent(t, nil, &llm.Model{ModelConfig: llm.ModelConfig{Name: "fake"}, Provider: &fakeModel{}})
	hub := NewHub(a, store)
	if _, errs := hub.Restore(); len(errs) > 0 {
		t.Fatal(errs)
	}
	s, _ := hub.Get("cut", false, "")
	if len(s.history) != 1 || s.history[0].Blocks[0].Text != "kept" {
		t.Fatalf("history %+v", s.history)
	}
	// The next write starts on a clean line.
	s.addUserBlocks([]llm.Block{{Type: llm.BlockText, Text: "more"}})
	hub.Close()
	raw, _ := os.ReadFile(path)
	for i, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("line %d is not valid JSON: %s", i+1, line)
		}
	}
}

func TestDeleteRemovesFiles(t *testing.T) {
	dir := t.TempDir()
	store, _ := OpenStore(dir)
	a := storeAgent(t, nil, &llm.Model{ModelConfig: llm.ModelConfig{Name: "fake"}, Provider: &fakeModel{}})
	hub := NewHub(a, store)
	defer hub.Close()
	hub.Get("gone", true, "")
	if err := hub.Delete("gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "gone")); !os.IsNotExist(err) {
		t.Fatalf("directory still there: %v", err)
	}
	if err := hub.Delete("gone"); err == nil {
		t.Fatal("second delete succeeded")
	}
}

func TestCompactMergesFinishedTurns(t *testing.T) {
	var in []Event
	add := func(typ, text string) {
		in = append(in, Event{Seq: int64(len(in) + 1), Type: typ, Text: text})
	}
	add(EvTurnStart, "")
	add(EvTextDelta, "a")
	add(EvTextDelta, "b")
	add(EvToolCall, "")
	add(EvTextDelta, "c")
	add(EvTurnEnd, "")
	add(EvTurnStart, "")
	add(EvTextDelta, "x") // a turn still running: left alone
	add(EvTextDelta, "y")

	got := compact(in, 100)
	var summary []string
	for _, e := range got {
		summary = append(summary, e.Type+":"+e.Text+":"+strconv.FormatInt(e.Seq, 10))
	}
	want := []string{"turn_start::1", "text_delta:ab:3", "tool_call::4", "text_delta:c:5",
		"turn_end::6", "turn_start::7", "text_delta:x:8", "text_delta:y:9"}
	if !reflect.DeepEqual(summary, want) {
		t.Fatalf("got  %v\nwant %v", summary, want)
	}
	if in[1].Text != "a" {
		t.Error("compact changed its input")
	}

	// Keeps the newest max, and Since works across the seq gaps.
	l := NewLog(3)
	l.restore(compact(in, 3))
	if s := l.Since(0); len(s) != 3 || s[0].Seq != 7 {
		t.Fatalf("Since(0) = %+v", s)
	}
	if s := l.Since(7); len(s) != 2 || s[0].Seq != 8 {
		t.Fatalf("Since(7) = %+v", s)
	}
}

func TestEventFileStaysBounded(t *testing.T) {
	store, _ := OpenStore(t.TempDir())
	f, err := store.create("cap", "m")
	if err != nil {
		t.Fatal(err)
	}
	l := NewLog(100)
	l.saver = f
	l.onSaveError = func(err error) { t.Error(err) }
	for turn := 0; turn < 200; turn++ {
		l.Append(Event{Type: EvTurnStart})
		for i := 0; i < 20; i++ {
			l.Append(Event{Type: EvTextDelta, Text: "w"})
		}
		l.Append(Event{Type: EvTurnEnd, Reason: "done"})
	}
	f.close()

	raw, _ := os.ReadFile(filepath.Join(store.dir, "cap", "events.jsonl"))
	if lines := strings.Count(string(raw), "\n"); lines >= 200 {
		t.Fatalf("events.jsonl has %d lines, want under 200", lines)
	}
	if len(l.Since(0)) >= 200 {
		t.Fatalf("log holds %d events in memory", len(l.Since(0)))
	}

	// What is on disk is what a restarted agent replays.
	again, _, saved, err := store.load("cap")
	if err != nil {
		t.Fatal(err)
	}
	defer again.close()
	l2 := NewLog(100)
	l2.restore(saved)
	if !reflect.DeepEqual(eventKeys(l2.Since(0)), eventKeys(l.Since(0))) {
		t.Fatal("restored events differ from the live log")
	}
	last := l.Since(0)[len(l.Since(0))-1]
	if last.Seq != 200*22 || l2.Append(Event{Type: "x"}).Seq != last.Seq+1 {
		t.Fatalf("numbering broken: last seq %d", last.Seq)
	}
	// Old turns were merged, so the kept window spans many turns.
	turns := 0
	for _, e := range l.Since(0) {
		if e.Type == EvTurnEnd {
			turns++
		}
	}
	if turns < 20 {
		t.Errorf("kept window spans %d turns, want at least 20", turns)
	}
}

func eventKeys(events []Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, strconv.FormatInt(e.Seq, 10)+e.Type+e.Text)
	}
	return out
}
