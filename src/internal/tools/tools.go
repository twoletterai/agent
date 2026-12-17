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
func NewRegistry() *Registry {
	return &Registry{tools: map[string]Tool{}}
}

// Add registers tools. A name that is already taken is an error.
func (r *Registry) Add(tools ...Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, tool := range tools {
		if _, taken := r.tools[tool.Name()]; taken {
			return fmt.Errorf("tool %q registered twice", tool.Name())
		}
		r.tools[tool.Name()] = tool
	}
	return nil
}

// Get returns a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	tool, ok := r.tools[name]
	return tool, ok
}

// List returns all tools sorted by name, so requests stay byte-identical and
// prompt caching keeps working.
func (r *Registry) List() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Tool, 0, len(r.tools))
	for _, tool := range r.tools {
		out = append(out, tool)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Validate checks that input is a JSON object holding every required field.
// Tool inputs are streamed without server-side validation, so a cut-off or
// malformed input must be caught here before the tool runs.
func Validate(schema Schema, input json.RawMessage) error {
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(input))
	if err := dec.Decode(&fields); err != nil {
		return fmt.Errorf("input is not a JSON object: %v", err)
	}
	if dec.More() {
		return fmt.Errorf("input has trailing data after the JSON object")
	}
	for _, name := range schema.Required {
		if _, ok := fields[name]; !ok {
			return fmt.Errorf("missing required field %q", name)
		}
	}
	return nil
}

// newTool makes a Tool from a function that takes its input as a struct
// of type In. The model's JSON input is decoded into In; unknown fields
// are rejected, so a typo in a field name is reported to the model
// instead of being silently ignored.
func newTool[In any](name, description string, schema Schema, run toolFunc[In]) Tool {
	return &funcTool{
		name:        name,
		description: description,
		schema:      schema,
		call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in In
			if err := decodeStrict(raw, &in); err != nil {
				return "", err
			}
			return run(ctx, in)
		},
	}
}

// toolFunc runs a tool with its decoded input.
type toolFunc[In any] func(ctx context.Context, in In) (string, error)

// noInput is the input of a tool that takes no fields.
type noInput struct{}

// decodeStrict unmarshals input into v, rejecting unknown fields.
func decodeStrict(input json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid input: %v", err)
	}
	return nil
}

// funcTool is a Tool made by newTool.
type funcTool struct {
	name        string
	description string
	schema      Schema
	call        func(ctx context.Context, input json.RawMessage) (string, error)
}

func (t *funcTool) Name() string        { return t.name }
func (t *funcTool) Description() string { return t.description }
func (t *funcTool) Schema() Schema      { return t.schema }

func (t *funcTool) Call(ctx context.Context, input json.RawMessage) (string, error) {
	return t.call(ctx, input)
}

// Schema building helpers.

func stringField(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func integerField(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}
