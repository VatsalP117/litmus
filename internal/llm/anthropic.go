package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultAnthropicBaseURL is the first-party Messages API host.
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	// AnthropicAPIVersion is sent as the anthropic-version header. On this
	// version sampling parameters (temperature/top_p/top_k) are rejected, so
	// CompletionRequest.Temperature is not forwarded.
	AnthropicAPIVersion = "2026-10-21"
)

// Anthropic implements Provider over the native Messages API (raw HTTP, no SDK,
// to keep the core binary dependency-free).
type Anthropic struct {
	APIKey  string
	BaseURL string
	Models  Models
	Headers map[string]string // extra non-secret headers sent on every call
	Client  *http.Client
}

func NewAnthropic(apiKey, baseURL string, models Models) *Anthropic {
	if baseURL == "" {
		baseURL = DefaultAnthropicBaseURL
	}
	return &Anthropic{
		APIKey:  apiKey,
		BaseURL: strings.TrimRight(baseURL, "/"),
		Models:  models,
		Client:  &http.Client{Timeout: 5 * time.Minute},
	}
}

func (a *Anthropic) Name() string { return "anthropic" }

// ModelFor implements ModelResolver.
func (a *Anthropic) ModelFor(t ModelTier) string { return a.Models.For(t) }

type anthCacheControl struct {
	Type string `json:"type"`
}

type anthBlock struct {
	Type         string            `json:"type"`
	Text         string            `json:"text,omitempty"`
	ID           string            `json:"id,omitempty"`
	Name         string            `json:"name,omitempty"`
	Input        json.RawMessage   `json:"input,omitempty"`
	ToolUseID    string            `json:"tool_use_id,omitempty"`
	Content      string            `json:"content,omitempty"`
	IsError      bool              `json:"is_error,omitempty"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

type anthMessage struct {
	Role    string            `json:"role"`
	Content []json.RawMessage `json:"content"`
}

type anthTool struct {
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	InputSchema  map[string]any    `json:"input_schema"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

type anthRequest struct {
	Model     string        `json:"model"`
	MaxTokens int           `json:"max_tokens"`
	System    []anthBlock   `json:"system,omitempty"`
	Messages  []anthMessage `json:"messages"`
	Tools     []anthTool    `json:"tools,omitempty"`
}

type anthResponse struct {
	Model      string            `json:"model"`
	StopReason string            `json:"stop_reason"`
	Content    []json.RawMessage `json:"content"`
	Usage      struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

// buildRequest converts a CompletionRequest to the Messages API body.
func (a *Anthropic) buildRequest(req CompletionRequest) (*anthRequest, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	out := &anthRequest{Model: a.Models.For(req.Tier), MaxTokens: maxTokens}
	if out.Model == "" {
		return nil, errors.New("llm: anthropic: no model configured for tier " + string(req.Tier))
	}

	system := req.System
	var msgs []Message
	for _, m := range req.Messages {
		if m.Role == "system" { // fold stray system messages into the system prompt
			system = strings.TrimSpace(system + "\n\n" + m.Content)
			continue
		}
		msgs = append(msgs, m)
	}
	if system != "" {
		blk := anthBlock{Type: "text", Text: system}
		if req.CacheSystem {
			blk.CacheControl = &anthCacheControl{Type: "ephemeral"}
		}
		out.System = []anthBlock{blk}
	}
	for i, t := range req.Tools {
		at := anthTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema}
		if req.CacheSystem && i == len(req.Tools)-1 {
			// Tools render before system; caching the last tool caches the tool list.
			at.CacheControl = &anthCacheControl{Type: "ephemeral"}
		}
		out.Tools = append(out.Tools, at)
	}

	for _, m := range msgs {
		role := m.Role
		var blocks []json.RawMessage
		switch m.Role {
		case "user":
			blocks = append(blocks, mustJSON(anthBlock{Type: "text", Text: m.Content}))
		case "tool":
			role = "user"
			blocks = append(blocks, mustJSON(anthBlock{Type: "tool_result", ToolUseID: m.ToolCallID, Content: m.Content, IsError: m.IsError}))
		case "assistant":
			if len(m.Native) > 0 {
				// Replay provider-native blocks unchanged (preserves thinking blocks).
				if err := json.Unmarshal(m.Native, &blocks); err != nil {
					return nil, fmt.Errorf("llm: anthropic: native assistant content: %w", err)
				}
				break
			}
			if m.Content != "" {
				blocks = append(blocks, mustJSON(anthBlock{Type: "text", Text: m.Content}))
			}
			for _, tc := range m.ToolCalls {
				input := tc.Input
				if input == nil {
					input = map[string]any{}
				}
				blocks = append(blocks, mustJSON(anthBlock{Type: "tool_use", ID: tc.ID, Name: tc.Name, Input: mustJSON(input)}))
			}
		default:
			return nil, fmt.Errorf("llm: anthropic: unsupported message role %q", m.Role)
		}
		if len(blocks) == 0 {
			continue
		}
		// Merge consecutive same-role messages: all tool_results of one turn
		// must travel in a single user message, followed by any user text.
		if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == role {
			out.Messages[n-1].Content = append(out.Messages[n-1].Content, blocks...)
		} else {
			out.Messages = append(out.Messages, anthMessage{Role: role, Content: blocks})
		}
	}
	return out, nil
}

func (a *Anthropic) Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	body, err := a.buildRequest(req)
	if err != nil {
		return nil, err
	}
	headers := make(map[string]string, len(a.Headers)+2)
	for k, v := range a.Headers {
		headers[k] = v
	}
	headers["x-api-key"] = a.APIKey
	headers["anthropic-version"] = AnthropicAPIVersion
	var resp anthResponse
	if err := postJSON(ctx, a.Client, "anthropic", a.BaseURL+"/v1/messages", headers, body, &resp); err != nil {
		return nil, err
	}

	out := &CompletionResponse{Model: resp.Model, StopReason: resp.StopReason}
	if out.Model == "" {
		out.Model = body.Model
	}
	var texts []string
	for _, raw := range resp.Content {
		var blk anthBlock
		if err := json.Unmarshal(raw, &blk); err != nil {
			return nil, fmt.Errorf("llm: anthropic: decode content block: %w", err)
		}
		switch blk.Type {
		case "text":
			texts = append(texts, blk.Text)
		case "tool_use":
			var input map[string]any
			if len(blk.Input) > 0 {
				if err := json.Unmarshal(blk.Input, &input); err != nil {
					return nil, fmt.Errorf("llm: anthropic: decode tool input for %s: %w", blk.Name, err)
				}
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: blk.ID, Name: blk.Name, Input: input})
		}
	}
	out.Content = strings.Join(texts, "\n")
	native, _ := json.Marshal(resp.Content)
	out.Native = native
	out.Usage = Usage{
		InputTokens:      resp.Usage.InputTokens,
		OutputTokens:     resp.Usage.OutputTokens,
		CacheReadTokens:  resp.Usage.CacheReadInputTokens,
		CacheWriteTokens: resp.Usage.CacheCreationInputTokens,
	}
	price, _ := PriceFor(out.Model)
	out.Usage.EstimatedCostUSD = price.Cost(out.Usage)
	if resp.StopReason == "refusal" {
		return out, fmt.Errorf("llm: anthropic: model refused the request")
	}
	return out, nil
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("llm: marshal %T: %v", v, err))
	}
	return b
}
