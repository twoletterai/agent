// Package tools holds the tools the model can call: the built-in file and
// memory tools, and adapters for tools served by tool packages.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
)

// Schema is a tool's JSON Schema for its input object.
type Schema struct {
	Properties map[string]any `json:"properties"`
	Required   []string       `json:"required,omitempty"`
}

// Tool is something the model can call.
type Tool interface {
	Name() string
	Description() string
	Schema() Schema
	// Call runs the tool. The returned string goes back to the model. An
	// error is reported to the model as a failed call, so make it readable.
	Call(ctx context.Context, input json.RawMessage) (string, error)
}

// Registry is the set of tools offered to the model.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{tools: map[string]Tool{}} }

// Add registers tools. A name that is already taken is an error.
func (r *Registry) Add(ts ...Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range ts {
		if _, dup := r.tools[t.Name()]; dup {
			return fmt.Errorf("tool %q registered twice", t.Name())
		}
		r.tools[t.Name()] = t
	}
	return nil
}

// Get returns a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// List returns all tools sorted by name, so requests stay byte-identical and
// prompt caching keeps working.
func (r *Registry) List() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Validate checks that input is a JSON object holding every required field.
// Tool inputs are streamed without server-side validation, so a cut-off or
// malformed input must be caught here before the tool runs.
func Validate(s Schema, input json.RawMessage) error {
	var obj map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(input))
	if err := dec.Decode(&obj); err != nil {
		return fmt.Errorf("input is not a JSON object: %v", err)
	}
	if dec.More() {
		return fmt.Errorf("input has trailing data after the JSON object")
	}
	for _, k := range s.Required {
		if _, ok := obj[k]; !ok {
			return fmt.Errorf("missing required field %q", k)
		}
	}
	return nil
}

// decodeStrict unmarshals input into v, rejecting unknown fields.
func decodeStrict(input json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid input: %v", err)
	}
	return nil
}

// funcTool adapts a function to Tool.
type funcTool struct {
	name, desc string
	schema     Schema
	fn         func(ctx context.Context, input json.RawMessage) (string, error)
}

func (t *funcTool) Name() string        { return t.name }
func (t *funcTool) Description() string { return t.desc }
func (t *funcTool) Schema() Schema      { return t.schema }
func (t *funcTool) Call(ctx context.Context, in json.RawMessage) (string, error) {
	return t.fn(ctx, in)
}

func str(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func intg(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
