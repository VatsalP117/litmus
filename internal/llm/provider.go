package llm

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrBudgetExceeded is returned when a review run hits config.LLM.MaxCostUSD.
var ErrBudgetExceeded = errors.New("llm: per-review cost budget exceeded")

type ModelTier string

const (
	TierFast   ModelTier = "fast"
	TierStrong ModelTier = "strong"
)

type Message struct {
	Role       string     `json:"role"` // system | user | assistant | tool
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// IsError marks a tool result that reports a failed tool execution.
	IsError bool `json:"is_error,omitempty"`
	// Native holds the provider's exact assistant content (e.g. Anthropic
	// content blocks including thinking blocks) so it can be replayed
	// unchanged on the next turn. Providers that don't need it ignore it.
	Native json.RawMessage `json:"native,omitempty"`
}

type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type ToolCall struct {
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

type CompletionRequest struct {
	Tier        ModelTier `json:"tier"`
	System      string    `json:"system,omitempty"`
	Messages    []Message `json:"messages"`
	Tools       []ToolDef `json:"tools,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Temperature float64   `json:"temperature,omitempty"`
	CacheSystem bool      `json:"cache_system,omitempty"`
	// Purpose labels the call in the trace (e.g. "skeptic").
	Purpose string `json:"purpose,omitempty"`
}

type Usage struct {
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	CacheReadTokens  int     `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int     `json:"cache_write_tokens,omitempty"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd"`
}

type CompletionResponse struct {
	Content    string          `json:"content"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	Usage      Usage           `json:"usage"`
	Model      string          `json:"model"`
	StopReason string          `json:"stop_reason,omitempty"`
	Native     json.RawMessage `json:"-"` // provider-native assistant content for replay
}

// AssistantMessage converts a response into the history message to append.
func (r *CompletionResponse) AssistantMessage() Message {
	return Message{Role: "assistant", Content: r.Content, ToolCalls: r.ToolCalls, Native: r.Native}
}

// Models maps tiers to concrete model IDs.
type Models struct {
	Fast   string
	Strong string
}

// For returns the model for a tier (strong when unset).
func (m Models) For(t ModelTier) string {
	if t == TierFast && m.Fast != "" {
		return m.Fast
	}
	return m.Strong
}

// Provider is implemented by Anthropic (native Messages API) and OpenAI-compatible adapters.
type Provider interface {
	Name() string
	Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error)
}
