package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/trace"
)

func TestAnthropicProviderWireFormatAndCaching(t *testing.T) {
	var gotBody map[string]any
	var gotAPIKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("x-api-key")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "claude-sonnet-4-6",
			"content": [{"type": "text", "text": "hello from claude"}],
			"usage": {"input_tokens": 100, "output_tokens": 25, "cache_read_input_tokens": 50}
		}`))
	}))
	defer srv.Close()

	p := NewAnthropicProvider("test-key", srv.URL, "claude-haiku-4-5", "claude-sonnet-4-6")
	resp, err := p.Complete(context.Background(), CompletionRequest{
		Tier:        TierStrong,
		System:      "You are a skeptic.",
		CacheSystem: true,
		Messages:    []Message{{Role: "user", Content: "check this"}},
	})
	if err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	if gotAPIKey != "test-key" {
		t.Fatalf("expected x-api-key test-key, got %q", gotAPIKey)
	}
	if resp.Content != "hello from claude" || resp.Usage.CacheReadTokens != 50 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if _, ok := gotBody["system"].([]any); !ok {
		t.Fatalf("expected cached system block array, got %#v", gotBody["system"])
	}
}

func TestOpenAICompatProviderToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "gpt-4o",
			"choices": [{
				"message": {
					"content": "",
					"tool_calls": [{
						"id": "call_1",
						"type": "function",
						"function": {"name": "read_file", "arguments": "{\"path\":\"a.ts\"}"}
					}]
				}
			}],
			"usage": {"prompt_tokens": 120, "completion_tokens": 30}
		}`))
	}))
	defer srv.Close()

	p := NewOpenAICompatProvider("sk-test", srv.URL, "gpt-4o-mini", "gpt-4o")
	resp, err := p.Complete(context.Background(), CompletionRequest{
		Tier:     TierStrong,
		Messages: []Message{{Role: "user", Content: "inspect"}},
	})
	if err != nil {
		t.Fatalf("Complete error: %v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read_file" {
		t.Fatalf("expected read_file tool call, got %+v", resp.ToolCalls)
	}
}

func TestBudgetProviderEnforcesCap(t *testing.T) {
	rec := trace.NewRecorder()
	mock := &MockProvider{
		Handler: func(_ context.Context, _ CompletionRequest, _ int) (*CompletionResponse, error) {
			return &CompletionResponse{
				Content: "ok",
				Model:   "mock",
				Usage:   Usage{EstimatedCostUSD: 0.15},
			}, nil
		},
	}
	bp := NewBudgetProvider(mock, 0.20, rec)

	if _, err := bp.Complete(context.Background(), CompletionRequest{Tier: TierFast}); err != nil {
		t.Fatalf("call 1 failed: %v", err)
	}
	if _, err := bp.Complete(context.Background(), CompletionRequest{Tier: TierFast}); err != nil {
		t.Fatalf("call 2 failed: %v", err)
	}
	// Spent 0.30 >= 0.20 cap -> call 3 must return ErrBudgetExceeded without calling mock again.
	if _, err := bp.Complete(context.Background(), CompletionRequest{Tier: TierFast}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}
	if len(mock.Calls) != 2 {
		t.Fatalf("expected 2 underlying calls, got %d", len(mock.Calls))
	}
}

func TestAgentLoopReadsFilesAndBlocksPathTraversal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "health.ts"), []byte("// Public liveness\nexport function handleHealth() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mock := &MockProvider{
		Handler: func(_ context.Context, req CompletionRequest, idx int) (*CompletionResponse, error) {
			if idx == 0 {
				return &CompletionResponse{
					ToolCalls: []ToolCall{
						{ID: "tc1", Name: "read_file", Input: map[string]any{"path": "health.ts"}},
						{ID: "tc2", Name: "read_file", Input: map[string]any{"path": "../../etc/passwd"}},
					},
				}, nil
			}
			// Verify second turn received tool outputs and blocked traversal.
			var sawHealth, sawEscapeErr bool
			for _, m := range req.Messages {
				if m.Role == "tool" && strings.Contains(m.Content, "Public liveness") {
					sawHealth = true
				}
				if m.Role == "tool" && strings.Contains(m.Content, "escapes repo root") {
					sawEscapeErr = true
				}
			}
			if !sawHealth || !sawEscapeErr {
				t.Fatalf("expected health content and escape error in tool outputs: %+v", req.Messages)
			}
			return &CompletionResponse{Content: `{"verdict":"drop","reason":"public health endpoint"}`}, nil
		},
	}

	out, turns, err := RunAgentLoop(context.Background(), AgentConfig{
		Provider:   mock,
		Toolbox:    &RepoToolbox{RepoRoot: dir},
		Tier:       TierStrong,
		UserPrompt: "check health.ts",
		MaxTurns:   4,
	})
	if err != nil {
		t.Fatalf("RunAgentLoop error: %v", err)
	}
	if turns != 2 || !strings.Contains(out, "drop") {
		t.Fatalf("unexpected agent output: turns=%d out=%q", turns, out)
	}
}
