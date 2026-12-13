package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrTurnCap is returned when the agent is still calling tools after MaxTurns.
var ErrTurnCap = errors.New("llm: agent turn cap reached")

// Tool is a tool the agent may call. Run must be side-effect free for review
// agents (read-only repo access); its string result is sent back verbatim.
type Tool struct {
	Def ToolDef
	Run func(ctx context.Context, input map[string]any) (string, error)
}

// AgentConfig configures one agent run.
type AgentConfig struct {
	Tier        ModelTier
	System      string
	Tools       []Tool
	MaxTurns    int // model calls, including the final answer; default 6
	MaxTokens   int // per call
	Purpose     string
	CacheSystem bool
	// MaxToolOutput truncates each tool result (bytes); default 20000.
	MaxToolOutput int
}

// AgentResult is the outcome of an agent run.
type AgentResult struct {
	Final     string    // final assistant text
	Turns     int       // model calls made
	ToolCalls int       // tools executed
	Usage     Usage     // summed over all turns
	Messages  []Message // full transcript (excluding system)
}

// finalTurnNotice is appended before the last allowed call so the model answers
// instead of requesting more tools it will not get.
const finalTurnNotice = "This is your final turn: tool calls will not be executed. Reply now with your final answer in the requested format."

// RunAgent drives a plain tool-calling loop: call the model, execute requested
// tools, append results, repeat until the model answers without tools or the
// turn cap is hit. Budget enforcement lives in the Provider (see Metered).
func RunAgent(ctx context.Context, p Provider, cfg AgentConfig, prompt string) (*AgentResult, error) {
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = 6
	}
	if cfg.MaxToolOutput <= 0 {
		cfg.MaxToolOutput = 20000
	}
	tools := make(map[string]Tool, len(cfg.Tools))
	defs := make([]ToolDef, 0, len(cfg.Tools))
	for _, t := range cfg.Tools {
		tools[t.Def.Name] = t
		defs = append(defs, t.Def)
	}

	res := &AgentResult{Messages: []Message{{Role: "user", Content: prompt}}}
	for turn := 1; turn <= cfg.MaxTurns; turn++ {
		if turn == cfg.MaxTurns && turn > 1 && len(defs) > 0 {
			res.Messages = append(res.Messages, Message{Role: "user", Content: finalTurnNotice})
		}
		resp, err := p.Complete(ctx, CompletionRequest{
			Tier:        cfg.Tier,
			System:      cfg.System,
			Messages:    res.Messages,
			Tools:       defs,
			MaxTokens:   cfg.MaxTokens,
			CacheSystem: cfg.CacheSystem,
			Purpose:     cfg.Purpose,
		})
		if resp != nil {
			res.Turns = turn
			addUsage(&res.Usage, resp.Usage)
		}
		if err != nil {
			return res, fmt.Errorf("llm: agent turn %d: %w", turn, err)
		}
		res.Messages = append(res.Messages, resp.AssistantMessage())
		if len(resp.ToolCalls) == 0 {
			res.Final = resp.Content
			return res, nil
		}
		if turn == cfg.MaxTurns {
			res.Final = resp.Content
			return res, ErrTurnCap
		}
		for _, tc := range resp.ToolCalls {
			out, isErr := runTool(ctx, tools, tc)
			if len(out) > cfg.MaxToolOutput {
				out = out[:cfg.MaxToolOutput] + "\n[truncated]"
			}
			res.ToolCalls++
			res.Messages = append(res.Messages, Message{Role: "tool", ToolCallID: tc.ID, Content: out, IsError: isErr})
		}
	}
	return res, ErrTurnCap
}

func runTool(ctx context.Context, tools map[string]Tool, tc ToolCall) (out string, isErr bool) {
	t, ok := tools[tc.Name]
	if !ok {
		return fmt.Sprintf("unknown tool %q", tc.Name), true
	}
	defer func() {
		if r := recover(); r != nil {
			out, isErr = fmt.Sprintf("tool %s panicked: %v", tc.Name, r), true
		}
	}()
	s, err := t.Run(ctx, tc.Input)
	if err != nil {
		return err.Error(), true
	}
	return s, false
}

func addUsage(dst *Usage, u Usage) {
	dst.InputTokens += u.InputTokens
	dst.OutputTokens += u.OutputTokens
	dst.CacheReadTokens += u.CacheReadTokens
	dst.CacheWriteTokens += u.CacheWriteTokens
	dst.EstimatedCostUSD += u.EstimatedCostUSD
}

// ExtractJSON decodes the first JSON object found in text into v. Models often
// wrap structured answers in prose or ``` fences; this tolerates both.
func ExtractJSON(text string, v any) error {
	for i := 0; i < len(text); i++ {
		if text[i] != '{' {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(text[i:]))
		if err := dec.Decode(v); err == nil {
			return nil
		}
	}
	return fmt.Errorf("llm: no JSON object in model output %q", truncateStr(text, 300))
}

// StringArg reads a required string tool argument.
func StringArg(input map[string]any, key string) (string, error) {
	v, ok := input[key]
	if !ok {
		return "", fmt.Errorf("missing required argument %q", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string", key)
	}
	return s, nil
}

// IntArg reads an optional integer tool argument (JSON numbers decode as float64).
func IntArg(input map[string]any, key string, def int) (int, error) {
	v, ok := input[key]
	if !ok || v == nil {
		return def, nil
	}
	f, ok := v.(float64)
	if !ok || f != float64(int(f)) {
		return 0, fmt.Errorf("argument %q must be an integer", key)
	}
	return int(f), nil
}
