package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/trace"
)

func TestAnthropicRequestShapeAndResponse(t *testing.T) {
	var got map[string]any
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(529) // overloaded: must be retried
			return
		}
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "k" || r.Header.Get("anthropic-version") != AnthropicAPIVersion {
			t.Errorf("bad request: %s %v", r.URL.Path, r.Header)
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[
			{"type":"thinking","thinking":"","signature":"sig"},
			{"type":"text","text":"checking"},
			{"type":"tool_use","id":"tu_2","name":"read_file","input":{"path":"b.ts"}}],
			"usage":{"input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":2000,"cache_creation_input_tokens":500}}`)
	}))
	defer srv.Close()

	a := NewAnthropic("k", srv.URL, Models{Fast: "claude-haiku-4-5", Strong: "claude-sonnet-4-6"})
	native := json.RawMessage(`[{"type":"thinking","thinking":"","signature":"s1"},{"type":"tool_use","id":"tu_1","name":"read_file","input":{"path":"a.ts"}}]`)
	resp, err := a.Complete(context.Background(), CompletionRequest{
		Tier:        TierStrong,
		System:      "be skeptical",
		CacheSystem: true,
		Temperature: 0.7,
		Tools:       []ToolDef{{Name: "read_file", InputSchema: map[string]any{"type": "object"}}},
		Messages: []Message{
			{Role: "user", Content: "q"},
			{Role: "assistant", Native: native},
			{Role: "tool", ToolCallID: "tu_1", Content: "file body"},
			{Role: "user", Content: "final turn"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected one retry, got %d attempts", attempts.Load())
	}

	if got["model"] != "claude-sonnet-4-6" {
		t.Errorf("model = %v", got["model"])
	}
	if _, ok := got["temperature"]; ok {
		t.Error("temperature must not be sent on this API version")
	}
	sys := got["system"].([]any)[0].(map[string]any)
	if sys["cache_control"] == nil {
		t.Error("system block missing cache_control")
	}
	tools := got["tools"].([]any)
	if tools[len(tools)-1].(map[string]any)["cache_control"] == nil {
		t.Error("last tool missing cache_control")
	}
	msgs := got["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("want user/assistant/user, got %d messages: %v", len(msgs), msgs)
	}
	asst := msgs[1].(map[string]any)["content"].([]any)
	if asst[0].(map[string]any)["signature"] != "s1" {
		t.Error("thinking block not replayed unchanged")
	}
	last := msgs[2].(map[string]any)["content"].([]any)
	if len(last) != 2 || last[0].(map[string]any)["type"] != "tool_result" || last[1].(map[string]any)["type"] != "text" {
		t.Errorf("tool_result and text must merge into one user message: %v", last)
	}

	if resp.Content != "checking" || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Input["path"] != "b.ts" {
		t.Errorf("resp = %+v", resp)
	}
	if resp.Usage.CacheReadTokens != 2000 || resp.Usage.CacheWriteTokens != 500 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	// 1000*3 + 100*15 + 2000*0.3 + 500*3.75 = 3000+1500+600+1875 = 6975 / 1e6
	if diff := resp.Usage.EstimatedCostUSD - 0.006975; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("cost = %v", resp.Usage.EstimatedCostUSD)
	}
	if !strings.Contains(string(resp.Native), `"signature":"sig"`) {
		t.Error("native content not preserved for replay")
	}
}

func TestAnthropicNonRetryableError(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":{"message":"bad"}}`)
	}))
	defer srv.Close()
	_, err := NewAnthropic("k", srv.URL, Models{Strong: "m"}).Complete(context.Background(), CompletionRequest{
		Messages: []Message{{Role: "user", Content: "x"}}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 || attempts.Load() != 1 {
		t.Fatalf("err=%v attempts=%d", err, attempts.Load())
	}
}

func TestOpenAICompatToolRoundTrip(t *testing.T) {
	var got oaiRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk" {
			t.Errorf("bad request %s %v", r.URL.Path, r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"model":"gpt-x","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
			"tool_calls":[{"id":"c2","type":"function","function":{"name":"grep","arguments":"{\"pattern\":\"auth\"}"}}]}}],
			"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":40}}}`)
	}))
	defer srv.Close()

	o := NewOpenAICompat("sk", srv.URL+"/v1", Models{Strong: "gpt-x"})
	resp, err := o.Complete(context.Background(), CompletionRequest{
		System: "sys",
		Tools:  []ToolDef{{Name: "grep", InputSchema: map[string]any{"type": "object"}}},
		Messages: []Message{
			{Role: "user", Content: "q"},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "grep", Input: map[string]any{"pattern": "x"}}}},
			{Role: "tool", ToolCallID: "c1", Content: "no match", IsError: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 4 || got.Messages[0].Role != "system" || got.Messages[2].ToolCalls[0].Function.Arguments != `{"pattern":"x"}` {
		t.Fatalf("request messages: %+v", got.Messages)
	}
	if got.Messages[2].Content != nil {
		t.Error("assistant tool-call message should have null content")
	}
	if *got.Messages[3].Content != "ERROR: no match" || got.Messages[3].ToolCallID != "c1" {
		t.Errorf("tool message: %+v", got.Messages[3])
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Input["pattern"] != "auth" {
		t.Errorf("tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.InputTokens != 60 || resp.Usage.CacheReadTokens != 40 || resp.Usage.EstimatedCostUSD <= 0 {
		t.Errorf("usage: %+v", resp.Usage)
	}
}

// scripted is a fake Provider returning canned responses in order.
type scripted struct {
	mu    sync.Mutex
	resps []*CompletionResponse
	reqs  []CompletionRequest
	model string
}

func (s *scripted) Name() string              { return "scripted" }
func (s *scripted) ModelFor(ModelTier) string { return s.model }
func (s *scripted) Complete(_ context.Context, req CompletionRequest) (*CompletionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, req)
	if len(s.resps) == 0 {
		return &CompletionResponse{Content: "done", Usage: Usage{InputTokens: 10, OutputTokens: 10}}, nil
	}
	r := s.resps[0]
	s.resps = s.resps[1:]
	return r, nil
}

func TestMeteredHardCap(t *testing.T) {
	rec := trace.NewRecorder()
	inner := &scripted{model: "claude-haiku-4-5"}
	// Each call reserves ~4096 output tokens * $5/MTok ≈ $0.0205; a $0.05 cap allows two.
	m := NewMetered(inner, 0.05, rec)
	var wg sync.WaitGroup
	var ok, refused atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Complete(context.Background(), CompletionRequest{Messages: []Message{{Role: "user", Content: "hi"}}})
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrBudgetExceeded):
				refused.Add(1)
			default:
				t.Errorf("unexpected err %v", err)
			}
		}()
	}
	wg.Wait()
	// Reservations are released after each call, so concurrency only ever
	// blocks calls; actual spend stays far under the cap.
	if ok.Load() < 2 || ok.Load()+refused.Load() != 10 {
		t.Fatalf("ok=%d refused=%d", ok.Load(), refused.Load())
	}
	if m.SpentUSD() > 0.05 {
		t.Fatalf("spent %v exceeds cap", m.SpentUSD())
	}
	var llmEvents int
	for _, e := range rec.Events {
		if e.Stage == "llm" {
			llmEvents++
		}
	}
	if llmEvents != 10 {
		t.Fatalf("want 10 llm trace events, got %d", llmEvents)
	}

	tiny := NewMetered(&scripted{model: "claude-haiku-4-5"}, 0.001, nil)
	if _, err := tiny.Complete(context.Background(), CompletionRequest{}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("tiny budget: want ErrBudgetExceeded, got %v", err)
	}
}

func TestMeteredUnknownModelIsPessimistic(t *testing.T) {
	p, known := PriceFor("some-local-model")
	if known || p != UnknownModelPrice {
		t.Fatal("unknown models must use the pessimistic price")
	}
	if p, known := PriceFor("claude-sonnet-4-6-20260101"); !known || p.Input != 3 {
		t.Fatalf("prefix match failed: %+v", p)
	}
	if p, _ := PriceFor("claude-opus-5-5"); p.Input != 4 {
		t.Fatalf("longest prefix must win (opus-5-5 vs opus-5): %+v", p)
	}
}

func TestRunAgent(t *testing.T) {
	inner := &scripted{resps: []*CompletionResponse{
		{ToolCalls: []ToolCall{{ID: "1", Name: "echo", Input: map[string]any{"s": "hi"}}, {ID: "2", Name: "nope"}}, Usage: Usage{InputTokens: 5}},
		{Content: `Verdict: {"verdict":"drop","reason":"public"}`, Usage: Usage{InputTokens: 7}},
	}}
	echo := Tool{Def: ToolDef{Name: "echo"}, Run: func(_ context.Context, in map[string]any) (string, error) {
		return StringArg(in, "s")
	}}
	res, err := RunAgent(context.Background(), inner, AgentConfig{Tools: []Tool{echo}, MaxTurns: 3}, "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Turns != 2 || res.ToolCalls != 2 || res.Usage.InputTokens != 12 {
		t.Fatalf("res = %+v", res)
	}
	// history: user, assistant(tool calls), tool(echo), tool(unknown), assistant(final)
	if len(res.Messages) != 5 || res.Messages[2].Content != "hi" || !res.Messages[3].IsError {
		t.Fatalf("messages = %+v", res.Messages)
	}
	var v struct{ Verdict, Reason string }
	if err := ExtractJSON(res.Final, &v); err != nil || v.Verdict != "drop" {
		t.Fatalf("extract: %+v %v", v, err)
	}
}

func TestRunAgentTurnCap(t *testing.T) {
	loop := &CompletionResponse{ToolCalls: []ToolCall{{ID: "x", Name: "echo"}}}
	inner := &scripted{resps: []*CompletionResponse{loop, loop, loop}}
	echo := Tool{Def: ToolDef{Name: "echo"}, Run: func(context.Context, map[string]any) (string, error) { return "", nil }}
	res, err := RunAgent(context.Background(), inner, AgentConfig{Tools: []Tool{echo}, MaxTurns: 3}, "go")
	if !errors.Is(err, ErrTurnCap) || res.Turns != 3 {
		t.Fatalf("want turn cap after 3 turns, got %v %+v", err, res)
	}
	lastReq := inner.reqs[2].Messages
	if lastReq[len(lastReq)-1].Content != finalTurnNotice {
		t.Fatal("final turn must carry the no-more-tools notice")
	}
}

func TestExtractJSONAndArgs(t *testing.T) {
	var v map[string]any
	if err := ExtractJSON("```json\n{\"a\": {\"b\": 1}}\n```", &v); err != nil || v["a"] == nil {
		t.Fatalf("fenced: %v %v", v, err)
	}
	if err := ExtractJSON("no json {here", &v); err == nil {
		t.Fatal("want error")
	}
	if n, err := IntArg(map[string]any{"n": 3.0}, "n", 0); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if _, err := IntArg(map[string]any{"n": 3.5}, "n", 0); err == nil {
		t.Fatal("want error for non-integer")
	}
}

func TestFromConfig(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	c := config.Default().LLM
	if _, err := FromConfig(c, getenv); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("want ErrNoCredentials, got %v", err)
	}
	env["ANTHROPIC_API_KEY"] = "k"
	if p, err := FromConfig(c, getenv); err != nil || p.Name() != "anthropic" {
		t.Fatal(p, err)
	}
	c.DefaultProvider = "openai_compat"
	c.BaseURL = "http://127.0.0.1:11434/v1"
	if p, err := FromConfig(c, getenv); err != nil || p.Name() != "openai_compat" {
		t.Fatalf("local endpoint needs no key: %v %v", p, err)
	}
}

func TestRequestHeaders(t *testing.T) {
	tests := []struct {
		name     string
		baseURL  string
		headers  map[string]string
		wantErr  bool
		wantKeys []string
		wantSess bool
	}{
		{name: "none", baseURL: "https://api.openai.com/v1"},
		{name: "custom", baseURL: "https://openrouter.ai/api/v1", headers: map[string]string{"http-referer": "x"}, wantKeys: []string{"Http-Referer"}},
		{name: "opencode auto session", baseURL: "https://opencode.ai/inference/go/openai/v1", wantKeys: []string{"X-Opencode-Session"}, wantSess: true},
		{name: "opencode explicit session kept", baseURL: "https://opencode.ai/inference/go/openai/v1", headers: map[string]string{"x-opencode-session": "fixed"}, wantKeys: []string{"X-Opencode-Session"}},
		{name: "auth refused", headers: map[string]string{"authorization": "Bearer k"}, wantErr: true},
		{name: "api key refused", headers: map[string]string{"X-API-KEY": "k"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := requestHeaders(config.LLMConfig{BaseURL: tt.baseURL, Headers: tt.headers})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if len(got) != len(tt.wantKeys) {
				t.Fatalf("got %v, want keys %v", got, tt.wantKeys)
			}
			for _, k := range tt.wantKeys {
				if _, ok := got[k]; !ok {
					t.Fatalf("missing %s in %v", k, got)
				}
			}
			if tt.wantSess && !strings.HasPrefix(got["X-Opencode-Session"], "litmus-") {
				t.Fatalf("session = %q", got["X-Opencode-Session"])
			}
			if v, ok := tt.headers["x-opencode-session"]; ok && got["X-Opencode-Session"] != v {
				t.Fatalf("explicit session overridden: %v", got)
			}
		})
	}
}

func TestOpenAICompatSendsExtraHeaders(t *testing.T) {
	var gotSess, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSess, gotAuth = r.Header.Get("X-Opencode-Session"), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"model":"m","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer srv.Close()
	o := NewOpenAICompat("sk", srv.URL+"/v1", Models{Strong: "m"})
	o.Headers = map[string]string{"X-Opencode-Session": "s1", "Authorization": "ignored"}
	if _, err := o.Complete(context.Background(), CompletionRequest{Tier: TierStrong, Messages: []Message{{Role: "user", Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	if gotSess != "s1" || gotAuth != "Bearer sk" {
		t.Fatalf("session=%q auth=%q", gotSess, gotAuth)
	}
}

func TestMeteredOutputTokens(t *testing.T) {
	tests := []struct {
		name    string
		minOut  int
		reqMax  int
		resp    *CompletionResponse
		wantMax int
		wantErr error
	}{
		{name: "default when unset", reqMax: 0, wantMax: DefaultMaxTokens},
		{name: "floor raises default", minOut: 16000, reqMax: 0, wantMax: 16000},
		{name: "floor raises small explicit", minOut: 16000, reqMax: 1500, wantMax: 16000},
		{name: "floor never lowers", minOut: 2000, reqMax: 8000, wantMax: 8000},
		{name: "openai length is truncation", reqMax: 100, wantMax: 100,
			resp: &CompletionResponse{StopReason: "length"}, wantErr: ErrOutputTruncated},
		{name: "anthropic max_tokens is truncation", reqMax: 100, wantMax: 100,
			resp: &CompletionResponse{StopReason: "max_tokens", Content: `{"verdict":`}, wantErr: ErrOutputTruncated},
		{name: "tool call at the limit is not an answer", reqMax: 100, wantMax: 100,
			resp: &CompletionResponse{StopReason: "length", ToolCalls: []ToolCall{{ID: "1", Name: "x"}}}},
		{name: "normal stop", reqMax: 100, wantMax: 100, resp: &CompletionResponse{StopReason: "stop", Content: "ok"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := &scripted{model: "claude-haiku-4-5"}
			if tt.resp != nil {
				inner.resps = []*CompletionResponse{tt.resp}
			}
			m := NewMetered(inner, 100, nil)
			m.SetMinOutputTokens(tt.minOut)
			_, err := m.Complete(context.Background(), CompletionRequest{MaxTokens: tt.reqMax, Messages: []Message{{Role: "user", Content: "hi"}}})
			if tt.wantErr == nil && err != nil || tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if got := inner.reqs[0].MaxTokens; got != tt.wantMax {
				t.Fatalf("MaxTokens sent = %d, want %d", got, tt.wantMax)
			}
		})
	}
}

type failing struct{ err error }

func (f failing) Name() string              { return "failing" }
func (f failing) ModelFor(ModelTier) string { return "claude-haiku-4-5" }
func (f failing) Complete(context.Context, CompletionRequest) (*CompletionResponse, error) {
	return nil, f.err
}

func TestMeteredFailures(t *testing.T) {
	cases := []struct {
		name      string
		inner     Provider
		wantCount int
		wantFirst string
	}{
		{"success", &scripted{model: "claude-haiku-4-5"}, 0, ""},
		{"usage limit", failing{errors.New("HTTP 429: usage limit")}, 2, "HTTP 429: usage limit"},
		{"cancelled", failing{context.Canceled}, 0, ""},
		{"cut off at max_tokens", &scripted{model: "claude-haiku-4-5", resps: []*CompletionResponse{{StopReason: "length"}}}, 1,
			"llm: model output truncated at max_tokens: claude-haiku-4-5 stopped after 0 output tokens (max_tokens=4096) before finishing; raise llm.max_output_tokens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMetered(tc.inner, 10, nil)
			for range 2 {
				_, _ = m.Complete(context.Background(), CompletionRequest{Tier: TierFast,
					Messages: []Message{{Role: "user", Content: "hi"}}})
			}
			n, first := m.Failures()
			if n != tc.wantCount || first != tc.wantFirst {
				t.Errorf("Failures() = %d, %q; want %d, %q", n, first, tc.wantCount, tc.wantFirst)
			}
		})
	}
}
