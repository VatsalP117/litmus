package llm

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// RepoToolbox exposes strictly read-only repository inspection tools for the custom Go agent loop.
type RepoToolbox struct {
	RepoRoot string
	Trace    *trace.Recorder
}

func (tb *RepoToolbox) ToolDefs() []ToolDef {
	return []ToolDef{
		{
			Name:        "read_file",
			Description: "Read a bounded line range from a repository file.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string"},
					"start_line": map[string]any{"type": "integer"},
					"end_line":   map[string]any{"type": "integer"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "find_references",
			Description: "Search repository source files for references to a symbol or identifier.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"symbol": map[string]any{"type": "string"},
				},
				"required": []string{"symbol"},
			},
		},
		{
			Name:        "git_blame",
			Description: "Inspect git blame history for a file and line range.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"file":       map[string]any{"type": "string"},
					"start_line": map[string]any{"type": "integer"},
					"end_line":   map[string]any{"type": "integer"},
				},
				"required": []string{"file"},
			},
		},
		{
			Name:        "read_pkg_types",
			Description: "Read installed .d.ts type declarations for a package in node_modules.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package_name": map[string]any{"type": "string"},
				},
				"required": []string{"package_name"},
			},
		},
	}
}

func (tb *RepoToolbox) Execute(ctx context.Context, call ToolCall) string {
	start := time.Now()
	var out string
	switch call.Name {
	case "read_file":
		out = tb.readFile(asString(call.Input["path"]), asInt(call.Input["start_line"], 1), asInt(call.Input["end_line"], 120))
	case "find_references":
		out = tb.findReferences(asString(call.Input["symbol"]))
	case "git_blame":
		file := asString(call.Input["file"])
		sl := asInt(call.Input["start_line"], 1)
		el := asInt(call.Input["end_line"], sl+20)
		res, err := git.Blame(ctx, tb.RepoRoot, file, sl, el)
		if err != nil {
			out = fmt.Sprintf("error: %v", err)
		} else {
			out = truncateString(res, 4000)
		}
	case "read_pkg_types":
		out = tb.readPkgTypes(asString(call.Input["package_name"]))
	default:
		out = fmt.Sprintf("error: unknown tool %q", call.Name)
	}
	if tb.Trace != nil {
		tb.Trace.Record("llm", "agent_tool", call.Name, time.Since(start), map[string]any{
			"input":      call.Input,
			"output_len": len(out),
		})
	}
	return out
}

func (tb *RepoToolbox) safeJoin(rel string) (string, error) {
	rootAbs, err := filepath.Abs(tb.RepoRoot)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(filepath.Join(rootAbs, rel))
	if clean != rootAbs && !strings.HasPrefix(clean, rootAbs+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes repo root: %s", rel)
	}
	return clean, nil
}

func (tb *RepoToolbox) readFile(rel string, startLine, endLine int) string {
	p, err := tb.safeJoin(rel)
	if err != nil {
		return "error: " + err.Error()
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return fmt.Sprintf("error: read %s: %v", rel, err)
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if startLine < 1 {
		startLine = 1
	}
	if endLine < startLine {
		endLine = startLine + 80
	}
	if endLine > len(lines) {
		endLine = len(lines)
	}
	var b strings.Builder
	for i := startLine; i <= endLine && i <= len(lines); i++ {
		fmt.Fprintf(&b, "%d: %s\n", i, lines[i-1])
	}
	return truncateString(b.String(), 6000)
}

func (tb *RepoToolbox) findReferences(symbol string) string {
	symbol = strings.TrimSpace(symbol)
	if symbol == "" {
		return "error: empty symbol"
	}
	var matches []string
	_ = filepath.WalkDir(tb.RepoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			n := d.Name()
			if n == ".git" || n == "node_modules" || n == "dist" || n == ".litmus" {
				return filepath.SkipDir
			}
			return nil
		}
		if len(matches) >= 30 {
			return fs.SkipAll
		}
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) > 256*1024 {
			return nil
		}
		rel, _ := filepath.Rel(tb.RepoRoot, path)
		rel = filepath.ToSlash(rel)
		for idx, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, symbol) {
				matches = append(matches, fmt.Sprintf("%s:%d: %s", rel, idx+1, strings.TrimSpace(line)))
				if len(matches) >= 30 {
					break
				}
			}
		}
		return nil
	})
	if len(matches) == 0 {
		return fmt.Sprintf("no references found for %q", symbol)
	}
	return strings.Join(matches, "\n")
}

func (tb *RepoToolbox) readPkgTypes(pkgName string) string {
	pkgName = strings.TrimSpace(pkgName)
	if pkgName == "" || strings.Contains(pkgName, "..") {
		return "error: invalid package_name"
	}
	candidates := []string{
		filepath.Join("node_modules", pkgName, "index.d.ts"),
		filepath.Join("node_modules", "@types", pkgName, "index.d.ts"),
	}
	for _, c := range candidates {
		p, err := tb.safeJoin(c)
		if err != nil {
			continue
		}
		if raw, err := os.ReadFile(p); err == nil {
			return truncateString(string(raw), 6000)
		}
	}
	return fmt.Sprintf("no .d.ts found for %q in node_modules", pkgName)
}

// AgentConfig configures the bounded custom Go tool-calling loop.
type AgentConfig struct {
	Provider    Provider
	Toolbox     *RepoToolbox
	Tier        ModelTier
	System      string
	UserPrompt  string
	MaxTurns    int
	MaxTokens   int
	CacheSystem bool
}

// RunAgentLoop runs a clean, inspectable Go tool-calling loop without external frameworks.
func RunAgentLoop(ctx context.Context, cfg AgentConfig) (string, int, error) {
	if cfg.Provider == nil {
		return "", 0, fmt.Errorf("agent: nil LLM provider")
	}
	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 6
	}
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 1500
	}

	var tools []ToolDef
	if cfg.Toolbox != nil {
		tools = cfg.Toolbox.ToolDefs()
	}

	messages := []Message{{Role: "user", Content: cfg.UserPrompt}}
	for turn := 1; turn <= maxTurns; turn++ {
		resp, err := cfg.Provider.Complete(ctx, CompletionRequest{
			Tier:        cfg.Tier,
			System:      cfg.System,
			Messages:    messages,
			Tools:       tools,
			MaxTokens:   maxTokens,
			CacheSystem: cfg.CacheSystem,
		})
		if err != nil {
			return "", turn, err
		}
		if len(resp.ToolCalls) == 0 || cfg.Toolbox == nil {
			return resp.Content, turn, nil
		}

		messages = append(messages, Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		for _, tc := range resp.ToolCalls {
			result := cfg.Toolbox.Execute(ctx, tc)
			messages = append(messages, Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    result,
			})
		}
	}

	// Final synthesis turn without tools so the model must emit its final answer.
	resp, err := cfg.Provider.Complete(ctx, CompletionRequest{
		Tier:        cfg.Tier,
		System:      cfg.System,
		Messages:    messages,
		MaxTokens:   maxTokens,
		CacheSystem: cfg.CacheSystem,
	})
	if err != nil {
		return "", maxTurns, err
	}
	return resp.Content, maxTurns + 1, nil
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asInt(v any, def int) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	default:
		return def
	}
}

func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n...[truncated]"
}
