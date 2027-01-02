// Package llm connects the agent to models.
//
// Sessions keep their conversation in the neutral types below, so one
// conversation can move between models and providers. Each provider lives
// in its own file and translates to and from its API:
//
//	anthropic.go  Claude, through the Anthropic Messages API
//	openai.go     any server speaking OpenAI Chat Completions: llama.cpp's
//	              llama-server, Ollama, vLLM, LM Studio, hosted providers
//
// The models an agent may use are listed in agent.yaml; see ModelConfig.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Provider names, as written in agent.yaml.
const (
	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"
)

// ModelConfig is one entry under models: in agent.yaml.
type ModelConfig struct {
	// Name is what clients use to pick this model.
	Name string `yaml:"name" json:"name"`
	// Description tells other models what this one is good for, when they
	// may delegate tasks to it.
	Description string `yaml:"description" json:"description,omitempty"`
	// Provider is the API to talk to: anthropic or openai.
	Provider string `yaml:"provider" json:"provider"`
	// Model is the provider's model id, e.g. claude-opus-5-5 or qwen3.
	Model string `yaml:"model" json:"model"`
	// BaseURL is the API address. Optional for anthropic; required for openai.
	BaseURL string `yaml:"base_url" json:"base_url,omitempty"`
	// APIKeyEnv names the environment variable holding the API key. For
	// anthropic it defaults to the SDK's own lookup (ANTHROPIC_API_KEY or an
	// `ant auth login` profile); for openai it may be empty for local servers.
	APIKeyEnv string `yaml:"api_key_env" json:"-"`
	// MaxTokens caps each response.
	MaxTokens int64 `yaml:"max_tokens" json:"max_tokens"`
	// ContextTokens is the size of the model's context. When a conversation
	// nears it, older messages are summarised. For a local model, set what
	// its server was started with.
	ContextTokens int `yaml:"context_tokens" json:"context_tokens"`
	// Effort (anthropic only): low, medium, high, xhigh or max.
	Effort string `yaml:"effort" json:"effort,omitempty"`
	// RefusalFallback (anthropic only, default on): when the model declines
	// on policy grounds, the API retries on a fallback model it picks.
	RefusalFallback *bool `yaml:"refusal_fallback" json:"-"`
}

// Validate checks the entry and fills in defaults.
func (m *ModelConfig) Validate() error {
	if m.Name == "" {
		return fmt.Errorf("a model has no name")
	}
	if m.Model == "" {
		return fmt.Errorf("model %s: model id is missing", m.Name)
	}
	if m.ContextTokens == 0 {
		// Current Claude models have more, but long requests cost more.
		m.ContextTokens = 200_000
		if m.Provider == ProviderOpenAI {
			m.ContextTokens = 32_768
		}
	}
	if m.ContextTokens < 4096 {
		return fmt.Errorf("model %s: context_tokens must be at least 4096", m.Name)
	}
	switch m.Provider {
	case ProviderAnthropic:
		if m.MaxTokens == 0 {
			m.MaxTokens = 64000
		}
		switch m.Effort {
		case "", "low", "medium", "high", "xhigh", "max":
		default:
			return fmt.Errorf("model %s: effort must be low, medium, high, xhigh or max, not %q", m.Name, m.Effort)
		}
	case ProviderOpenAI:
		if m.BaseURL == "" {
			return fmt.Errorf("model %s: provider openai needs base_url", m.Name)
		}
		if m.MaxTokens == 0 {
			m.MaxTokens = int64(min(8192, m.ContextTokens/4))
		}
		if m.Effort != "" {
			return fmt.Errorf("model %s: effort only applies to provider anthropic", m.Name)
		}
	default:
		return fmt.Errorf("model %s: provider must be %q or %q, not %q",
			m.Name, ProviderAnthropic, ProviderOpenAI, m.Provider)
	}
	if m.MaxTokens < 0 {
		return fmt.Errorf("model %s: max_tokens must be positive", m.Name)
	}
	return nil
}

// Provider sends one request to a model and streams its response.
type Provider interface {
	// Stream calls onText with text as it arrives and returns the complete
	// response. When ctx is cancelled it must return promptly.
	Stream(ctx context.Context, req Request, onText func(string)) (*Response, error)
}

// Request is everything one model call needs.
type Request struct {
	System   string
	Messages []Message
	Tools    []ToolDef
}

// ToolDef describes a tool to the model.
type ToolDef struct {
	Name        string
	Description string
	Properties  map[string]any
	Required    []string
}

// Roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Message is one turn of the conversation.
type Message struct {
	Role   string  `json:"role"`
	Blocks []Block `json:"blocks"`
}

// Block types.
const (
	BlockText       = "text"
	BlockToolUse    = "tool_use"    // assistant: a tool call
	BlockToolResult = "tool_result" // user: a tool's output
	BlockOpaque     = "opaque"      // provider-specific, e.g. Claude's thinking
)

// Block is one piece of a message.
//
// Blocks are also how sessions are saved to disk, so the JSON names below
// are a file format: change them only with a migration.
type Block struct {
	Type string `json:"type"`

	Text string `json:"text,omitempty"` // text; tool_result output

	ToolUseID string          `json:"tool_use_id,omitempty"` // tool_use, tool_result
	ToolName  string          `json:"tool_name,omitempty"`   // tool_use
	Input     json.RawMessage `json:"input,omitempty"`       // tool_use
	IsError   bool            `json:"is_error,omitempty"`    // tool_result

	// Opaque blocks are kept and sent back, unchanged, only to the provider
	// that produced them. Claude's thinking blocks must be returned this way.
	Provider string          `json:"provider,omitempty"`
	Raw      json.RawMessage `json:"raw,omitempty"`
}

// Stop reasons.
const (
	StopEnd       = "end_turn"
	StopToolUse   = "tool_use"
	StopMaxTokens = "max_tokens"
	StopRefusal   = "refusal" // the model declined; Response.Detail says why
)

// Response is a model's complete reply.
type Response struct {
	Message    Message
	StopReason string
	Detail     string
	// Tokens is the size of the request and the response together, or 0 if
	// the provider did not say.
	Tokens int
}

// IsTooLong reports whether a provider refused a request because it does
// not fit the model's context. There is no standard error for this, so it
// goes by the wording of the common servers.
func IsTooLong(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, phrase := range []string{
		"prompt is too long",                 // Claude
		"exceed context limit",               // Claude, with max_tokens
		"context_length_exceeded",            // OpenAI
		"maximum context length",             // OpenAI, vLLM
		"exceeds the available context size", // llama-server
		"exceed_context_size",                // llama-server
		"context length",                     // Ollama, LM Studio
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// ToolUses returns the response's tool calls.
func (r *Response) ToolUses() []Block {
	var out []Block
	for _, b := range r.Message.Blocks {
		if b.Type == BlockToolUse {
			out = append(out, b)
		}
	}
	return out
}

// Model is a configured model and the provider that serves it.
type Model struct {
	ModelConfig
	Provider
}

// Models is the set of models an agent may use.
type Models struct {
	byName      map[string]*Model
	defaultName string
}

// NewModels builds a provider for each configured model. defaultName must
// be one of them.
func NewModels(configs []ModelConfig, defaultName string) (*Models, error) {
	m := &Models{byName: map[string]*Model{}, defaultName: defaultName}
	for _, c := range configs {
		if err := c.Validate(); err != nil {
			return nil, err
		}
		if _, dup := m.byName[c.Name]; dup {
			return nil, fmt.Errorf("model %q is listed twice", c.Name)
		}
		var p Provider
		var err error
		switch c.Provider {
		case ProviderAnthropic:
			p, err = newAnthropic(c)
		case ProviderOpenAI:
			p, err = newOpenAI(c)
		}
		if err != nil {
			return nil, fmt.Errorf("model %s: %w", c.Name, err)
		}
		m.byName[c.Name] = &Model{ModelConfig: c, Provider: p}
	}
	if _, ok := m.byName[defaultName]; !ok {
		return nil, fmt.Errorf("default_model %q is not in models", defaultName)
	}
	return m, nil
}

// NewModelsFrom wraps already-built models; for tests.
func NewModelsFrom(defaultName string, models ...*Model) *Models {
	m := &Models{byName: map[string]*Model{}, defaultName: defaultName}
	for _, x := range models {
		m.byName[x.Name] = x
	}
	return m
}

// Get returns a model by name.
func (m *Models) Get(name string) (*Model, error) {
	x, ok := m.byName[name]
	if !ok {
		return nil, fmt.Errorf("unknown model %q (available: %v)", name, m.Names())
	}
	return x, nil
}

// Default returns the name of the default model.
func (m *Models) Default() string { return m.defaultName }

// Names returns the model names, sorted.
func (m *Models) Names() []string {
	out := make([]string, 0, len(m.byName))
	for n := range m.byName {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// List returns the models' configs, sorted by name.
func (m *Models) List() []ModelConfig {
	var out []ModelConfig
	for _, n := range m.Names() {
		out = append(out, m.byName[n].ModelConfig)
	}
	return out
}
