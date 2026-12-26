package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/vatsalpatel/litmus/internal/trace"
)

// ModelResolver is implemented by providers that can say which model a tier maps to.
type ModelResolver interface {
	ModelFor(ModelTier) string
}

// Metered wraps a Provider with a hard USD budget and flight-recorder logging.
//
// The cap is hard: before each call it reserves a worst-case cost (all input
// billed at the cache-write rate plus the full max_tokens of output). A call
// whose reservation would cross the cap is refused with ErrBudgetExceeded, so
// actual spend can never exceed MaxUSD. After the call the reservation is
// replaced by the actual cost reported by the provider.
type Metered struct {
	inner  Provider
	maxUSD float64
	rec    *trace.Recorder

	minOut int // floor for every call's MaxTokens (llm.max_output_tokens)

	mu       sync.Mutex
	spent    float64 // actual + outstanding reservations
	actual   float64
	calls    int
	refusals int
	failed   int    // provider calls that returned an error
	firstErr string // the first such error, for reports
}

// DefaultMaxTokens is used for budgeting when a request leaves MaxTokens unset.
const DefaultMaxTokens = 4096

func NewMetered(inner Provider, maxUSD float64, rec *trace.Recorder) *Metered {
	return &Metered{inner: inner, maxUSD: maxUSD, rec: rec}
}

// ErrOutputTruncated means the model hit max_tokens before finishing its
// answer (often because a reasoning model spent the budget thinking).
var ErrOutputTruncated = errors.New("llm: model output truncated at max_tokens")

// SetMinOutputTokens raises every later call's MaxTokens to at least n
// (llm.max_output_tokens). n <= 0 leaves calls unchanged.
func (m *Metered) SetMinOutputTokens(n int) { m.minOut = n }

func (m *Metered) Name() string { return m.inner.Name() }

// SpentUSD returns the actual cost of completed calls.
func (m *Metered) SpentUSD() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.actual
}

// Failures returns how many provider calls failed (HTTP errors, rate or
// usage limits, timeouts, answers cut off at max_tokens; not budget refusals or
// cancellation) and the first
// such error. A review with failures ran degraded: the LLM steps that failed
// were skipped.
func (m *Metered) Failures() (int, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failed, m.firstErr
}

// Calls returns the number of provider calls made (excluding budget refusals).
func (m *Metered) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *Metered) Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	if req.MaxTokens <= 0 {
		req.MaxTokens = DefaultMaxTokens
	}
	if m.minOut > req.MaxTokens {
		req.MaxTokens = m.minOut
	}
	model := ""
	if r, ok := m.inner.(ModelResolver); ok {
		model = r.ModelFor(req.Tier)
	}
	price, known := PriceFor(model)
	estIn := estimateInputTokens(req)
	reserve := price.WorstCase(estIn, req.MaxTokens)

	m.mu.Lock()
	if m.spent+reserve > m.maxUSD {
		spent := m.spent
		m.refusals++
		m.mu.Unlock()
		m.record("budget refused call", req, model, nil, 0, ErrBudgetExceeded, map[string]any{
			"reserve_usd": reserve, "spent_usd": spent, "max_cost_usd": m.maxUSD,
		})
		return nil, fmt.Errorf("%w: next call reserves $%.4f, $%.4f of $%.4f already committed",
			ErrBudgetExceeded, reserve, spent, m.maxUSD)
	}
	m.spent += reserve
	m.calls++
	m.mu.Unlock()

	start := time.Now()
	resp, err := m.inner.Complete(ctx, req)
	dur := time.Since(start)

	cost := 0.0
	if resp != nil {
		if model == "" {
			model = resp.Model
			price, known = PriceFor(model)
		}
		cost = resp.Usage.EstimatedCostUSD
		if c := price.Cost(resp.Usage); c > cost {
			cost = c // never trust a provider-side estimate lower than our own
		}
		resp.Usage.EstimatedCostUSD = cost
	} else if err != nil && !errors.Is(err, context.Canceled) {
		// Failed before a response: the request may still have been billed for
		// input; keep a conservative input-only charge.
		cost = float64(estIn) * price.Input / 1e6
	}

	if err == nil && resp != nil && len(resp.ToolCalls) == 0 && truncated(resp.StopReason) {
		err = fmt.Errorf("%w: %s stopped after %d output tokens (max_tokens=%d) before finishing; raise llm.max_output_tokens",
			ErrOutputTruncated, model, resp.Usage.OutputTokens, req.MaxTokens)
	}

	m.mu.Lock()
	m.spent += cost - reserve
	m.actual += cost
	if err != nil && !errors.Is(err, context.Canceled) {
		m.failed++
		if m.firstErr == "" {
			m.firstErr = err.Error()
		}
	}
	m.mu.Unlock()
	m.record("completion", req, model, resp, dur, err, map[string]any{"price_known": known, "reserve_usd": reserve})
	return resp, err
}

func (m *Metered) record(msg string, req CompletionRequest, model string, resp *CompletionResponse, dur time.Duration, err error, extra map[string]any) {
	if m.rec == nil {
		return
	}
	meta := map[string]any{
		"purpose":       req.Purpose,
		"tier":          string(req.Tier),
		"model":         model,
		"messages":      len(req.Messages),
		"tools_offered": len(req.Tools),
		"system_sha256": shortHash(req.System),
		"max_tokens":    req.MaxTokens,
	}
	if n := len(req.Messages); n > 0 {
		last := req.Messages[n-1]
		meta["last_message_role"] = last.Role
		meta["last_message"] = truncateStr(last.Content, 2000)
	}
	for k, v := range extra {
		meta[k] = v
	}
	if resp != nil {
		meta["input_tokens"] = resp.Usage.InputTokens
		meta["output_tokens"] = resp.Usage.OutputTokens
		meta["cache_read_tokens"] = resp.Usage.CacheReadTokens
		meta["cache_write_tokens"] = resp.Usage.CacheWriteTokens
		meta["cost_usd"] = resp.Usage.EstimatedCostUSD
		meta["stop_reason"] = resp.StopReason
		meta["response"] = truncateStr(resp.Content, 2000)
		if len(resp.ToolCalls) > 0 {
			calls := make([]map[string]any, 0, len(resp.ToolCalls))
			for _, tc := range resp.ToolCalls {
				calls = append(calls, map[string]any{"name": tc.Name, "input": tc.Input})
			}
			meta["tool_calls"] = calls
		}
	}
	if err != nil {
		meta["error"] = err.Error()
	}
	m.rec.Record("llm", m.inner.Name(), msg, dur, meta)
}

// estimateInputTokens over-approximates input size at ~3 bytes per token.
func estimateInputTokens(req CompletionRequest) int {
	b, _ := json.Marshal(struct {
		S string
		M []Message
		T []ToolDef
	}{req.System, req.Messages, req.Tools})
	return len(b)/3 + 16
}

func shortHash(s string) string {
	if s == "" {
		return ""
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// truncated reports whether a stop reason means the output-token limit was
// hit: "length" (OpenAI-compatible) or "max_tokens" (Anthropic).
func truncated(stopReason string) bool {
	return stopReason == "length" || stopReason == "max_tokens"
}
