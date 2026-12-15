package session

// Sessions on disk. Each session is a directory:
//
//	<dir>/<id>/meta.json      id, current model, created time
//	<dir>/<id>/history.jsonl  the conversation, one change per line
//	<dir>/<id>/events.jsonl   the event log, one event per line; rewritten
//	                          when the log compacts (see Log)
//
// Both .jsonl files are appended to (events.jsonl is also replaced whole
// by a rename), so a crash can at worst cut
// off the last line, which loading skips. history.jsonl holds two kinds
// of line: {"append": message} adds a message, {"extend": [blocks]} adds
// blocks to the last message (the session merges user input into a user
// message that has not been answered yet).

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/twoletterai/agent/src/internal/llm"
)

// Store saves sessions under a directory.
type Store struct{ dir string }

// OpenStore creates dir if needed.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

type meta struct {
	ID      string    `json:"id"`
	Model   string    `json:"model"`
	Created time.Time `json:"created"`
}

type historyLine struct {
	Append *llm.Message `json:"append,omitempty"`
	Extend []llm.Block  `json:"extend,omitempty"`
}

// List returns the ids of saved sessions, sorted.
func (st *Store) List() ([]string, error) {
	entries, err := os.ReadDir(st.dir)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && validID.MatchString(e.Name()) {
			if _, err := os.Stat(filepath.Join(st.dir, e.Name(), "meta.json")); err == nil {
				ids = append(ids, e.Name())
			}
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// Delete removes a saved session.
func (st *Store) Delete(id string) error {
	if !validID.MatchString(id) {
		return fmt.Errorf("invalid session id %q", id)
	}
	return os.RemoveAll(filepath.Join(st.dir, id))
}

// files is one session's open files.
type files struct {
	dir     string
	mu      sync.Mutex
	history *os.File
	events  *os.File
	meta    meta
}

// create starts a new session on disk.
func (st *Store) create(id, model string) (*files, error) {
	dir := filepath.Join(st.dir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f := &files{dir: dir, meta: meta{ID: id, Model: model, Created: time.Now().UTC()}}
	if err := f.writeMeta(); err != nil {
		return nil, err
	}
	return f, f.open()
}

// load reads a saved session and opens its files for appending.
func (st *Store) load(id string) (*files, []llm.Message, []Event, error) {
	dir := filepath.Join(st.dir, id)
	f := &files{dir: dir}
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, nil, nil, err
	}
	if err := json.Unmarshal(raw, &f.meta); err != nil {
		return nil, nil, nil, fmt.Errorf("meta.json: %w", err)
	}

	var history []llm.Message
	err = readLines(filepath.Join(dir, "history.jsonl"), func(line []byte) error {
		var h historyLine
		if err := json.Unmarshal(line, &h); err != nil {
			return err
		}
		switch {
		case h.Append != nil:
			history = append(history, *h.Append)
		case len(h.Extend) > 0 && len(history) > 0:
			last := &history[len(history)-1]
			last.Blocks = append(last.Blocks, h.Extend...)
		}
		return nil
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("history.jsonl: %w", err)
	}

	var events []Event
	err = readLines(filepath.Join(dir, "events.jsonl"), func(line []byte) error {
		var e Event
		if err := json.Unmarshal(line, &e); err != nil {
			return err
		}
		events = append(events, e)
		return nil
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("events.jsonl: %w", err)
	}
	return f, history, events, f.open()
}

// readLines calls fn for each line, then truncates the file after the last
// good line. A last line that is cut off or does not parse is a write
// interrupted by a crash: it is dropped, so later appends start on a clean
// line. A bad line before the end is an error.
func readLines(path string, fn func([]byte) error) error {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()

	var good int64 // bytes up to the end of the last good line
	r := bufio.NewReader(file)
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}
		if len(line) == 0 {
			break
		}
		perr := errors.New("line was cut off")
		if line[len(line)-1] == '\n' {
			if perr = fn(line); perr == nil {
				good += int64(len(line))
				continue
			}
		}
		if _, peekErr := r.Peek(1); peekErr == io.EOF {
			break // the last line: drop it
		}
		return fmt.Errorf("line %d: %v", n, perr)
	}
	if st, err := file.Stat(); err == nil && st.Size() > good {
		return os.Truncate(path, good)
	}
	return nil
}

func (f *files) open() error {
	var err error
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if f.history, err = os.OpenFile(filepath.Join(f.dir, "history.jsonl"), flags, 0o600); err != nil {
		return err
	}
	if f.events, err = os.OpenFile(filepath.Join(f.dir, "events.jsonl"), flags, 0o600); err != nil {
		f.history.Close()
		return err
	}
	return nil
}

// writeMeta replaces meta.json atomically.
func (f *files) writeMeta() error {
	b, err := json.MarshalIndent(f.meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(f.dir, "meta.json.tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(f.dir, "meta.json"))
}

func writeLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func (f *files) appendMessage(m llm.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return writeLine(f.history, historyLine{Append: &m})
}

func (f *files) extendLast(blocks []llm.Block) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return writeLine(f.history, historyLine{Extend: blocks})
}

func (f *files) appendEvent(e Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return writeLine(f.events, e)
}

// replaceEvents rewrites events.jsonl to hold just events, through a
// temporary file and a rename, so a crash leaves the old or the new file.
func (f *files) replaceEvents(events []Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := filepath.Join(f.dir, "events.jsonl")
	tmp, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(tmp)
	for _, e := range events {
		if err = writeLine(w, e); err != nil {
			break
		}
	}
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		os.Remove(path + ".tmp")
		return err
	}
	// The open handle still points at the old, now unlinked, file.
	next, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	f.events.Close()
	f.events = next
	return nil
}

func (f *files) setModel(model string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.meta.Model = model
	return f.writeMeta()
}

func (f *files) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history.Close()
	f.events.Close()
}
