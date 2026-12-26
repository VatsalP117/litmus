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

// DefaultOpenAIBaseURL is used when llm.base_url is empty.
const DefaultOpenAIBaseURL = "https://api.openai.com/v1"

// OpenAICompat implements Provider over a /chat/completions endpoint (OpenAI,
// OpenRouter, Gemini's OpenAI-compatible endpoint, local Ollama, ...).
type OpenAICompat struct {
	APIKey  string // optional (e.g. local Ollama)
	BaseURL string // includes the version path, e.g. https://api.openai.com/v1
	Models  Models
	Headers map[string]string // extra non-secret headers sent on every call
	Client  *http.Client
}

func NewOpenAICompat(apiKey, baseURL string, models Models) *OpenAICompat {
	if baseURL == "" {
		baseURL = DefaultOpenAIBaseURL
	}
	return &OpenAICompat{
		APIKey:  apiKey,
		BaseURL: strings.TrimRight(baseURL, "/"),
		Models:  models,
		Client:  &http.Client{Timeout: 5 * time.Minute},
	}
}

func (o *OpenAICompat) Name() string { return "openai_compat" }

// ModelFor implements ModelResolver.
func (o *OpenAICompat) ModelFor(t ModelTier) string { return o.Models.For(t) }

type oaiToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaiMessage struct {
	Role       string        `json:"role"`
	Content    *string       `json:"content"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	// ReasoningContent is a thinking model's reasoning. DeepSeek rejects a
	// tool-calling conversation whose earlier reasoning is not sent back.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// oaiNative is what Message.Native holds for this provider.
type oaiNative struct {
	ReasoningContent string `json:"reasoning_content"`
}

type oaiTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type oaiRequest struct {
	Model       string       `json:"model"`
	Messages    []oaiMessage `json:"messages"`
	Tools       []oaiTool    `json:"tools,omitempty"`
	MaxTokens   int          `json:"max_tokens,omitempty"`
	Temperature *float64     `json:"temperature,omitempty"`
}

type oaiResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string     `json:"finish_reason"`
		Message      oaiMessage `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

func strPtr(s string) *string { return &s }

func (o *OpenAICompat) buildRequest(req CompletionRequest) (*oaiRequest, error) {
	out := &oaiRequest{Model: o.Models.For(req.Tier), MaxTokens: req.MaxTokens}
	if out.Model == "" {
		return nil, errors.New("llm: openai_compat: no model configured for tier " + string(req.Tier))
	}
	if req.Temperature != 0 {
		t := req.Temperature
		out.Temperature = &t
	}
	if req.System != "" {
		out.Messages = append(out.Messages, oaiMessage{Role: "system", Content: strPtr(req.System)})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "system", "user":
			out.Messages = append(out.Messages, oaiMessage{Role: m.Role, Content: strPtr(m.Content)})
		case "tool":
			content := m.Content
			if m.IsError {
				content = "ERROR: " + content
			}
			out.Messages = append(out.Messages, oaiMessage{Role: "tool", Content: strPtr(content), ToolCallID: m.ToolCallID})
		case "assistant":
			om := oaiMessage{Role: "assistant"}
			var native oaiNative
			if len(m.Native) > 0 && json.Unmarshal(m.Native, &native) == nil {
				om.ReasoningContent = native.ReasoningContent
			}
			if m.Content != "" || len(m.ToolCalls) == 0 {
				om.Content = strPtr(m.Content)
			}
			for _, tc := range m.ToolCalls {
				args, err := json.Marshal(tc.Input)
				if err != nil {
					return nil, fmt.Errorf("llm: openai_compat: encode tool args: %w", err)
				}
				otc := oaiToolCall{ID: tc.ID, Type: "function"}
				otc.Function.Name = tc.Name
				otc.Function.Arguments = string(args)
				om.ToolCalls = append(om.ToolCalls, otc)
			}
			out.Messages = append(out.Messages, om)
		default:
			return nil, fmt.Errorf("llm: openai_compat: unsupported message role %q", m.Role)
		}
	}
	for _, t := range req.Tools {
		ot := oaiTool{Type: "function"}
		ot.Function.Name = t.Name
		ot.Function.Description = t.Description
		ot.Function.Parameters = t.InputSchema
		out.Tools = append(out.Tools, ot)
	}
	return out, nil
}

func (o *OpenAICompat) Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	body, err := o.buildRequest(req)
	if err != nil {
		return nil, err
	}
	headers := make(map[string]string, len(o.Headers)+1)
	for k, v := range o.Headers {
		headers[k] = v
	}
	if o.APIKey != "" {
		headers["Authorization"] = "Bearer " + o.APIKey
	}
	var resp oaiResponse
	if err := postJSON(ctx, o.Client, "openai_compat", o.BaseURL+"/chat/completions", headers, body, &resp); err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, errors.New("llm: openai_compat: response has no choices")
	}
	choice := resp.Choices[0]
	out := &CompletionResponse{Model: resp.Model, StopReason: choice.FinishReason}
	if out.Model == "" {
		out.Model = body.Model
	}
	if choice.Message.Content != nil {
		out.Content = *choice.Message.Content
	}
	if r := choice.Message.ReasoningContent; r != "" {
		native, err := json.Marshal(oaiNative{ReasoningContent: r})
		if err != nil {
			return nil, fmt.Errorf("llm: openai_compat: encode reasoning: %w", err)
		}
		out.Native = native
	}
	for _, tc := range choice.Message.ToolCalls {
		var input map[string]any
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
				return nil, fmt.Errorf("llm: openai_compat: decode tool args for %s: %w", tc.Function.Name, err)
			}
		}
		out.ToolCalls = append(out.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Input: input})
	}
	cached := resp.Usage.PromptTokensDetails.CachedTokens
	out.Usage = Usage{
		InputTokens:     resp.Usage.PromptTokens - cached,
		OutputTokens:    resp.Usage.CompletionTokens,
		CacheReadTokens: cached,
	}
	price, _ := PriceFor(out.Model)
	out.Usage.EstimatedCostUSD = price.Cost(out.Usage)
	return out, nil
}
