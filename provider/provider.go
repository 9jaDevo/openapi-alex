// Package provider holds the conversation types and the one provider Alex
// speaks to: the Openapi AI Chat API.
package provider

import "context"

// ToolCall is a function call requested by the model.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Message is one entry of the conversation.
type Message struct {
	Role       string     `json:"role"` // system, user, assistant, tool
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`   // assistant messages that request tools
	ToolCallID string     `json:"tool_call_id,omitempty"` // tool messages: the call they answer
}

type ToolDefinition struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// Usage is what one request consumed, as Openapi reports it.
type Usage struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	CachedTokens     int     `json:"cached_tokens"`    // prompt tokens served from the provider's cache
	FirstToken       float64 `json:"ttft_s,omitempty"` // seconds to the first streamed text
	Cost             float64 `json:"cost_eur"`         // EUR charged
	CostKnown        bool    `json:"cost_known"`       // false when Openapi did not report the charge
}

type Response struct {
	Content   string
	ToolCalls []ToolCall
	// BadCalls counts tool calls in the answer that could not be read.
	BadCalls int
	// Truncated: the model stopped at a limit (time, spending cap, output).
	Truncated bool
	Usage     Usage
}

// StreamHandler receives text as the model generates it.
type StreamHandler struct {
	OnContent func(delta string)
}

type ModelInfo struct {
	ID   string
	Name string
	Note string // shown beside the model in the menu (its prices)
}

type Provider interface {
	Name() string
	ModelName() string
	SetModel(model string)
	// Chat streams one completion, calling h as text arrives, and returns the
	// assembled response once the model is done.
	Chat(ctx context.Context, messages []Message, tools []ToolDefinition, h StreamHandler) (Response, error)
	ListModels(ctx context.Context) ([]ModelInfo, error)
}
