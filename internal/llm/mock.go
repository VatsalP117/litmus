package llm

import (
	"context"
	"sync"
)

// MockProvider is a deterministic LLMProvider for unit and integration tests.
type MockProvider struct {
	mu      sync.Mutex
	Handler func(ctx context.Context, req CompletionRequest, callIndex int) (*CompletionResponse, error)
	Calls   []CompletionRequest
}

func (m *MockProvider) Name() string { return "mock" }

func (m *MockProvider) Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	m.mu.Lock()
	idx := len(m.Calls)
	m.Calls = append(m.Calls, req)
	h := m.Handler
	m.mu.Unlock()

	if h != nil {
		return h(ctx, req, idx)
	}
	return &CompletionResponse{
		Content: "{}",
		Model:   "mock-model",
		Usage:   Usage{InputTokens: 10, OutputTokens: 10, EstimatedCostUSD: 0.0001},
	}, nil
}
