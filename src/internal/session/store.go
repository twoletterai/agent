package session

// Saving sessions to disk. Each session is a folder:
//
//	<dir>/<id>/meta.json      the id, the current model, when it was created
//	<dir>/<id>/history.jsonl  the conversation, one change per line
//	<dir>/<id>/events.jsonl   the event log, one event per line
//
// New lines are appended as the session runs, so a crash can at worst cut
// off the last line; loading drops it. events.jsonl is also rewritten
// whole when the log compacts.
//
// history.jsonl has three kinds of line:
//
//	{"append": message}   add a message
//	{"extend": [blocks]}  add blocks to the last message (see history.go)
//	{"replace": [messages]}  start over with these (see context.go)

import (
	"bufio"
	"bytes"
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

// storage saves one session. diskSession saves it to files; memoryOnly
// saves nothing.
type storage interface {
	eventSaver
	appendMessage(llm.Message) error
	extendLastMessage([]llm.Block) error
	replaceHistory([]llm.Message) error
	setModel(name string) error
	close()
}

// memoryOnly is the storage of a session that is not saved.
type memoryOnly struct{}

func (memoryOnly) appendEvent(Event) error             { return nil }
func (memoryOnly) replaceEvents([]Event) error         { return nil }
func (memoryOnly) appendMessage(llm.Message) error     { return nil }
func (memoryOnly) extendLastMessage([]llm.Block) error { return nil }
func (memoryOnly) replaceHistory([]llm.Message) error  { return nil }
func (memoryOnly) setModel(string) error               { return nil }
func (memoryOnly) close()                              {}

// Store is the folder that holds saved sessions.
type Store struct {
	dir string
}

// OpenStore uses dir, creating it if needed.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// meta is the content of meta.json.
type meta struct {
	ID      string    `json:"id"`
	Model   string    `json:"model"`
	Created time.Time `json:"created"`
}

// historyLine is one line of history.jsonl. Exactly one field is set.
type historyLine struct {
	Append  *llm.Message  `json:"append,omitempty"`
	Extend  []llm.Block   `json:"extend,omitempty"`
	Replace []llm.Message `json:"replace,omitempty"`
}

// List returns the ids of the saved sessions, sorted.
func (st *Store) List() ([]string, error) {
	entries, err := os.ReadDir(st.dir)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		if !entry.IsDir() || !validID.MatchString(entry.Name()) {
			continue
		}
		if _, err := os.Stat(filepath.Join(st.dir, entry.Name(), "meta.json")); err == nil {
			ids = append(ids, entry.Name())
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

// diskSession is one saved session's folder and open files.
type diskSession struct {
	dir string

	mu      sync.Mutex // guards everything below
	meta    meta
	history *os.File // history.jsonl, open for appending
	events  *os.File // events.jsonl, open for appending
}

// create starts saving a new session.
func (st *Store) create(id, model string) (*diskSession, error) {
	dir := filepath.Join(st.dir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	d := &diskSession{
		dir:  dir,
		meta: meta{ID: id, Model: model, Created: time.Now().UTC()},
	}
	if err := d.writeMeta(); err != nil {
		return nil, err
	}
	if err := d.openFiles(); err != nil {
		return nil, err
	}
	return d, nil
}

// load reads a saved session and opens its files to carry on saving.
func (st *Store) load(id string) (*diskSession, []llm.Message, []Event, error) {
	d := &diskSession{dir: filepath.Join(st.dir, id)}

	raw, err := os.ReadFile(d.path("meta.json"))
	if err != nil {
		return nil, nil, nil, err
	}
	if err := json.Unmarshal(raw, &d.meta); err != nil {
		return nil, nil, nil, fmt.Errorf("meta.json: %w", err)
	}

	history, err := readHistory(d.path("history.jsonl"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("history.jsonl: %w", err)
	}
	events, err := readEvents(d.path("events.jsonl"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("events.jsonl: %w", err)
	}

	if err := d.openFiles(); err != nil {
		return nil, nil, nil, err
	}
	return d, history, events, nil
}

func readHistory(path string) ([]llm.Message, error) {
	var history []llm.Message
	err := readLines(path, func(line []byte) error {
		var h historyLine
		if err := json.Unmarshal(line, &h); err != nil {
			return err
		}
		if len(h.Replace) > 0 {
			history = h.Replace
		} else if h.Append != nil {
			history = append(history, *h.Append)
		} else if len(h.Extend) > 0 && len(history) > 0 {
			last := &history[len(history)-1]
			last.Blocks = append(last.Blocks, h.Extend...)
		}
		return nil
	})
	return history, err
}

func readEvents(path string) ([]Event, error) {
	var events []Event
	err := readLines(path, func(line []byte) error {
		var e Event
		if err := json.Unmarshal(line, &e); err != nil {
			return err
		}
		events = append(events, e)
		return nil
	})
	return events, err
}

// readLines calls parse for each line of a .jsonl file. A missing file
// has no lines.
//
// If the agent crashed while writing, the last line may be cut off. That
// line is dropped and the file is truncated after the last good line, so
// the next write starts on a clean line. A bad line anywhere else is an
// error: the file is damaged, not just cut off.
func readLines(path string, parse func(line []byte) error) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	good := 0 // bytes up to the end of the last good line
	for lineNo := 1; good < len(data); lineNo++ {
		rest := data[good:]
		end := bytes.IndexByte(rest, '\n')
		if end < 0 {
			break // the last line has no newline: it was cut off
		}
		line := rest[:end+1]
		isLast := good+len(line) == len(data)

		if err := parse(line); err != nil {
			if isLast {
				break // a garbled last line: treat it as cut off
			}
			return fmt.Errorf("line %d: %v", lineNo, err)
		}
		good += len(line)
	}

	if good < len(data) {
		return os.Truncate(path, int64(good))
	}
	return nil
}

func (d *diskSession) path(name string) string {
	return filepath.Join(d.dir, name)
}

func (d *diskSession) openFiles() error {
	var err error
	if d.history, err = openForAppend(d.path("history.jsonl")); err != nil {
		return err
	}
	if d.events, err = openForAppend(d.path("events.jsonl")); err != nil {
		d.history.Close()
		return err
	}
	return nil
}

func openForAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// writeMeta replaces meta.json. It writes a new file and renames it over
// the old one, so a crash leaves one or the other, never half of each.
func (d *diskSession) writeMeta() error {
	data, err := json.MarshalIndent(d.meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := d.path("meta.json.tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.path("meta.json"))
}

// writeLine writes v as one line of JSON.
func writeLine(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

func (d *diskSession) appendMessage(m llm.Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return writeLine(d.history, historyLine{Append: &m})
}

func (d *diskSession) extendLastMessage(blocks []llm.Block) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return writeLine(d.history, historyLine{Extend: blocks})
}

func (d *diskSession) replaceHistory(msgs []llm.Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return writeLine(d.history, historyLine{Replace: msgs})
}

func (d *diskSession) appendEvent(e Event) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return writeLine(d.events, e)
}

// replaceEvents rewrites events.jsonl to hold just events. Like writeMeta,
// it writes a new file and renames it over the old one.
func (d *diskSession) replaceEvents(events []Event) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	path := d.path("events.jsonl")
	if err := writeEventsFile(path+".tmp", events); err != nil {
		os.Remove(path + ".tmp")
		return err
	}
	// Windows cannot replace a file that is open.
	d.events.Close()
	renameErr := os.Rename(path+".tmp", path)
	if renameErr != nil {
		os.Remove(path + ".tmp")
	}
	// Open the new file, or the old one again if the rename failed.
	file, err := openForAppend(path)
	if err != nil {
		return errors.Join(renameErr, err)
	}
	d.events = file
	return renameErr
}

// writeEventsFile writes events to a new file at path and flushes it to
// disk.
func writeEventsFile(path string, events []Event) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()

	w := bufio.NewWriter(file)
	for _, e := range events {
		if err := writeLine(w, e); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return file.Sync()
}

func (d *diskSession) setModel(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.meta.Model = name
	return d.writeMeta()
}

func (d *diskSession) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.history.Close()
	d.events.Close()
}
