package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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
	s.appendUser([]llm.Block{{Type: llm.BlockText, Text: "more"}})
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
