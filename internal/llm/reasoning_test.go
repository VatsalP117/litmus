package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Reasoning returned with a tool call must be sent back on the next turn, and
// must not appear at all for models that return none.
func TestOpenAICompatReplaysReasoning(t *testing.T) {
	for _, tc := range []struct{ name, reasoning string }{{"thinking model", "check line 3"}, {"plain model", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			var second map[string]any
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				msg := map[string]any{"role": "assistant", "content": "done"}
				if calls == 1 {
					msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
						"id": "c1", "type": "function", "function": map[string]any{"name": "look", "arguments": "{}"}}}}
					if tc.reasoning != "" {
						msg["reasoning_content"] = tc.reasoning
					}
				} else if err := json.NewDecoder(r.Body).Decode(&second); err != nil {
					t.Error(err)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"model": "m", "choices": []any{map[string]any{"message": msg}}})
			}))
			defer srv.Close()
			look := Tool{Def: ToolDef{Name: "look"}, Run: func(context.Context, map[string]any) (string, error) { return "ok", nil }}
			res, err := RunAgent(context.Background(), NewOpenAICompat("k", srv.URL, Models{Strong: "m"}),
				AgentConfig{Tier: TierStrong, Tools: []Tool{look}}, "hi")
			if err != nil || res.Final != "done" {
				t.Fatalf("final %q, err %v", res.Final, err)
			}
			got, present := second["messages"].([]any)[1].(map[string]any)["reasoning_content"]
			if present != (tc.reasoning != "") || (present && got != tc.reasoning) {
				t.Errorf("replayed reasoning_content = %v (present %v), want %q", got, present, tc.reasoning)
			}
		})
	}
}
