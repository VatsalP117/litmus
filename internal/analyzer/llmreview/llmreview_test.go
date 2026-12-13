package llmreview

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// diff: src/a.ts adds lines 3-4 (line 2 is context, line 5 context).
func testDiffs() []core.FileDiff {
	return []core.FileDiff{
		{Path: "src/a.ts", Hunks: []core.DiffHunk{{
			OldStart: 1, OldLines: 3, NewStart: 1, NewLines: 5,
			Lines: []string{" export function f(x: number) {", "   const y = x;", "+  if (x > 0) return y / x;", "+  return 0;", "-  return y;", " }"},
		}}},
		{Path: "package-lock.json", Hunks: []core.DiffHunk{{NewStart: 1, NewLines: 1, Lines: []string{"+{}"}}}},
		{Path: "src/gone.ts", IsDeleted: true, Hunks: []core.DiffHunk{{OldStart: 1, OldLines: 1, Lines: []string{"-x"}}}},
	}
}

func TestBuildPrompt(t *testing.T) {
	prompt, files := buildPrompt(testDiffs())
	if len(files) != 1 || files["src/a.ts"] == nil {
		t.Fatalf("files = %v, want only src/a.ts", files)
	}
	for _, want := range []string{"=== src/a.ts", "    3 +   if (x > 0) return y / x;", "    4 +   return 0;", "      -   return y;", "    5   }"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "package-lock") || strings.Contains(prompt, "gone.ts") {
		t.Errorf("prompt includes skipped files:\n%s", prompt)
	}
	if got := files["src/a.ts"].added; !got[3] || !got[4] || got[2] || got[5] {
		t.Errorf("added lines = %v, want {3,4}", got)
	}
}

func TestValidate(t *testing.T) {
	_, files := buildPrompt(testDiffs())
	ok := func(r rawFinding) rawFinding {
		if r.File == "" {
			r.File = "src/a.ts"
		}
		if r.Title == "" {
			r.Title = "Division result ignores x"
		}
		if r.Body == "" {
			r.Body = "body"
		}
		if r.Confidence == 0 {
			r.Confidence = 0.8
		}
		return r
	}
	tests := []struct {
		name   string
		in     rawFinding
		reason string // "" = kept
	}{
		{"on added line", ok(rawFinding{StartLine: 3, Severity: "high"}), ""},
		{"range overlapping added", ok(rawFinding{StartLine: 1, EndLine: 3}), ""},
		{"diff-style path prefix", ok(rawFinding{File: "b/src/a.ts", StartLine: 4}), ""},
		{"context line only", ok(rawFinding{StartLine: 2}), "not added"},
		{"unknown file", ok(rawFinding{File: "src/other.ts", StartLine: 3}), "not part of"},
		{"skipped lockfile", ok(rawFinding{File: "package-lock.json", StartLine: 1}), "not part of"},
		{"no line", ok(rawFinding{}), "missing start_line"},
		{"huge range", ok(rawFinding{StartLine: 3, EndLine: 300}), "spans"},
		{"low confidence", ok(rawFinding{StartLine: 3, Confidence: 0.3}), "confidence"},
		{"confidence above 1", ok(rawFinding{StartLine: 3, Confidence: 7}), "confidence"},
		{"empty body", rawFinding{File: "src/a.ts", StartLine: 3, Title: "t", Body: " ", Confidence: 0.9}, "missing title"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, rej := Validate([]rawFinding{tc.in}, files)
			if tc.reason == "" {
				if len(got) != 1 {
					t.Fatalf("rejected: %+v", rej)
				}
				f := got[0]
				if f.Grade != core.GradeInferred || f.Analyzer != Name || f.File != "src/a.ts" {
					t.Errorf("finding = %+v", f)
				}
				if !strings.HasPrefix(f.ID, "llmreview:src/a.ts:") {
					t.Errorf("id = %s", f.ID)
				}
				return
			}
			if len(got) != 0 || len(rej) != 1 || !strings.Contains(rej[0].Reason, tc.reason) {
				t.Fatalf("got %+v, rejected %+v; want reason containing %q", got, rej, tc.reason)
			}
		})
	}
}

func TestValidateRanksDedupesAndCaps(t *testing.T) {
	h := core.DiffHunk{NewStart: 1, NewLines: 20}
	for i := 0; i < 20; i++ {
		h.Lines = append(h.Lines, "+line")
	}
	_, files := buildPrompt([]core.FileDiff{{Path: "src/b.ts", IsNew: true, Hunks: []core.DiffHunk{h}}})
	f := func(line int, sev, title string, conf float64) rawFinding {
		return rawFinding{File: "src/b.ts", StartLine: line, Title: title, Body: "b", Confidence: conf, Severity: sev}
	}
	raw := []rawFinding{
		f(1, "low", "l1", 0.7), f(2, "low", "l2", 0.7), f(3, "low", "l3", 0.95),
		f(3, "high", "dup of 3", 0.9), // same start line as l3: dropped
		f(4, "medium", "m4", 0.7), f(5, "low", "l5", 0.6),
		f(6, "CRITICAL", "critical one", 0.9), f(7, "blocker", "odd severity", 0.8),
	}
	got, rej := Validate(raw, files)
	if len(got) != MaxFindings {
		t.Fatalf("kept %d, want cap %d (rejected %+v)", len(got), MaxFindings, rej)
	}
	var titles []string
	for _, g := range got {
		titles = append(titles, g.Title)
	}
	// critical, then medium by confidence (odd severity -> medium 0.8, m4 0.7), then low by confidence.
	if want := "critical one,odd severity,m4,l3,l1"; strings.Join(titles, ",") != want {
		t.Errorf("order = %v, want %s", titles, want)
	}
	var dup, capped int
	for _, r := range rej {
		switch {
		case strings.Contains(r.Reason, "duplicate"):
			dup++
		case strings.Contains(r.Reason, "cap"):
			capped++
		}
	}
	if dup != 1 || capped != 2 {
		t.Errorf("dup=%d capped=%d, want 1 and 2: %+v", dup, capped, rej)
	}
}

// scripted plays canned model turns and records requests.
type scripted struct {
	mu      sync.Mutex
	turns   []llm.CompletionResponse
	reqs    []llm.CompletionRequest
	failErr error
}

func (s *scripted) Name() string                  { return "scripted" }
func (s *scripted) ModelFor(llm.ModelTier) string { return "claude-sonnet-4-6" }
func (s *scripted) Complete(_ context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, req)
	if s.failErr != nil {
		return nil, s.failErr
	}
	r := s.turns[0]
	s.turns = s.turns[1:]
	r.Usage = llm.Usage{InputTokens: 500, OutputTokens: 50}
	return &r, nil
}

func newRC(t *testing.T, p llm.Provider) *analyzer.ReviewContext {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "export function f(x: number) {\n  const y = x;\n  if (x > 0) return y / x;\n  return 0;\n}\n"
	if err := os.WriteFile(filepath.Join(root, "src/a.ts"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	rc := &analyzer.ReviewContext{RepoRoot: root, Diffs: testDiffs(), Config: config.Default(), Trace: trace.NewRecorder()}
	if p != nil {
		rc.LLM = p
	}
	return rc
}

func TestRunAgentLoop(t *testing.T) {
	answer := `I checked the callers.
{"findings": [
 {"file": "src/a.ts", "start_line": 3, "end_line": 3, "severity": "high", "title": "Always returns 1 for positive x",
  "body": "y equals x, so y / x is 1 for every positive input; the caller expects a ratio.", "evidence": ["src/a.ts:2"], "confidence": 0.85, "grade": "PROVEN"},
 {"file": "src/a.ts", "start_line": 2, "severity": "low", "title": "context only", "body": "b", "confidence": 0.9}
]}`
	p := &scripted{turns: []llm.CompletionResponse{
		{ToolCalls: []llm.ToolCall{{ID: "1", Name: "find_references", Input: map[string]any{"symbol": "f"}}}},
		{Content: answer},
	}}
	rc := newRC(t, p)
	got, err := New().Run(context.Background(), rc)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("findings = %+v, want 1", got)
	}
	f := got[0]
	if f.Grade != core.GradeInferred || f.Severity != core.SeverityHigh || f.StartLine != 3 || !strings.Contains(f.Proof, "src/a.ts:2") {
		t.Errorf("finding = %+v", f)
	}
	req := p.reqs[0]
	if req.Tier != llm.TierStrong || req.Purpose != Name || !req.CacheSystem {
		t.Errorf("request = tier %s purpose %s cache %v", req.Tier, req.Purpose, req.CacheSystem)
	}
	var names []string
	for _, d := range req.Tools {
		names = append(names, d.Name)
	}
	if strings.Join(names, ",") != "read_file,find_references,git_blame,read_pkg_types" {
		t.Errorf("tools = %v", names)
	}
	if !strings.Contains(req.Messages[0].Content, "    3 +   if (x > 0)") {
		t.Errorf("prompt lacks numbered diff:\n%s", req.Messages[0].Content)
	}
	// The tool result reached the model.
	second := p.reqs[1].Messages
	if tr := second[len(second)-1]; tr.Role != "tool" || !strings.Contains(tr.Content, "src/a.ts:1:") {
		t.Errorf("tool result = %+v", tr)
	}
}

func TestRunDisabledOrNoLLM(t *testing.T) {
	if got, err := New().Run(context.Background(), newRC(t, nil)); err != nil || got != nil {
		t.Errorf("no LLM: got %v, %v", got, err)
	}
	p := &scripted{}
	rc := newRC(t, p)
	rc.Config.Analyzers.LLMReview.Enabled = false
	if got, err := New().Run(context.Background(), rc); err != nil || got != nil || len(p.reqs) != 0 {
		t.Errorf("disabled: got %v, %v, %d calls", got, err, len(p.reqs))
	}
}

func TestRunErrors(t *testing.T) {
	p := &scripted{failErr: llm.ErrBudgetExceeded}
	if _, err := New().Run(context.Background(), newRC(t, p)); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Errorf("budget error not surfaced: %v", err)
	}
	p = &scripted{turns: []llm.CompletionResponse{{Content: "looks fine to me"}}}
	if _, err := New().Run(context.Background(), newRC(t, p)); err == nil {
		t.Error("unparseable answer should fail the analyzer")
	}
	// Turn cap with a usable final answer still yields findings.
	rc := newRC(t, nil)
	rc.Config.Analyzers.LLMReview.MaxToolTurns = 1
	p = &scripted{turns: []llm.CompletionResponse{{Content: `{"findings": []}`, ToolCalls: []llm.ToolCall{{ID: "1", Name: "read_file", Input: map[string]any{"path": "src/a.ts"}}}}}}
	rc.LLM = p
	if got, err := New().Run(context.Background(), rc); err != nil || len(got) != 0 {
		t.Errorf("turn cap: %v, %v", got, err)
	}
}

func toolByName(t *testing.T, root, rev, name string) llm.Tool {
	t.Helper()
	for _, tl := range Tools(root, rev) {
		if tl.Def.Name == name {
			return tl
		}
	}
	t.Fatalf("no tool %s", name)
	return llm.Tool{}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFindReferences(t *testing.T) {
	root := t.TempDir()
	write(t, root, "src/a.ts", "export function total() {}\nconst subtotal = 1;\ntotal();\n")
	write(t, root, "node_modules/x/index.js", "total()\n")
	run := toolByName(t, root, "", "find_references").Run
	out, err := run(context.Background(), map[string]any{"symbol": "total"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "src/a.ts:1:") || !strings.Contains(out, "src/a.ts:3:") || strings.Contains(out, "src/a.ts:2:") || strings.Contains(out, "node_modules") {
		t.Errorf("references = %q", out)
	}
	if _, err := run(context.Background(), map[string]any{"symbol": "a.*b"}); err == nil {
		t.Error("non-identifier accepted")
	}
}

func TestGitBlame(t *testing.T) {
	root := t.TempDir()
	write(t, root, "src/a.ts", "one\ntwo\nthree\n")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=Ada", "-c", "user.email=ada@example.com", "add", "."},
		{"-c", "user.name=Ada", "-c", "user.email=ada@example.com", "commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run := toolByName(t, root, "HEAD", "git_blame").Run
	out, err := run(context.Background(), map[string]any{"path": "src/a.ts", "start_line": 2.0, "end_line": 3.0})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Ada") || !strings.Contains(out, "two") || strings.Contains(out, "one") {
		t.Errorf("blame = %q", out)
	}
	for _, bad := range []string{"../etc/passwd", "/etc/passwd", "--output=x", "src/missing.ts"} {
		if _, err := run(context.Background(), map[string]any{"path": bad, "start_line": 1.0}); err == nil {
			t.Errorf("path %q accepted", bad)
		}
	}
}

func TestReadPkgTypes(t *testing.T) {
	root := t.TempDir()
	write(t, root, "node_modules/withtypes/package.json", `{"name":"withtypes","types":"./dist/main.d.ts"}`)
	write(t, root, "node_modules/withtypes/dist/main.d.ts", "export declare function get(url: string): Promise<string>;\n")
	write(t, root, "node_modules/withtypes/dist/extra.d.ts", "export type X = 1;\n")
	write(t, root, "node_modules/withtypes/dist/impl.js", "secret()\n")
	write(t, root, "node_modules/plain/index.d.ts", "export declare const plain: 1;\n")
	write(t, root, "node_modules/untyped/package.json", `{"name":"untyped"}`)
	write(t, root, "node_modules/@types/untyped/index.d.ts", "export declare const fromDT: 1;\n")
	write(t, root, "node_modules/@types/scope__lib/index.d.ts", "export declare const scoped: 1;\n")

	run := toolByName(t, root, "", "read_pkg_types").Run
	tests := []struct {
		in   map[string]any
		want string // substring; "" = error expected
	}{
		{map[string]any{"package": "withtypes"}, "declare function get"},
		{map[string]any{"package": "withtypes", "file": "dist/extra.d.ts"}, "type X"},
		{map[string]any{"package": "plain"}, "plain: 1"},
		{map[string]any{"package": "untyped"}, "fromDT"},
		{map[string]any{"package": "@scope/lib"}, "scoped: 1"},
		{map[string]any{"package": "withtypes", "file": "dist/impl.js"}, ""},
		{map[string]any{"package": "withtypes", "file": "../plain/index.d.ts"}, ""},
		{map[string]any{"package": "../../etc"}, ""},
		{map[string]any{"package": "missing"}, ""},
	}
	for _, tc := range tests {
		out, err := run(context.Background(), tc.in)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%v: accepted, got %q", tc.in, out)
			}
			continue
		}
		if err != nil || !strings.Contains(out, tc.want) {
			t.Errorf("%v = %q, %v; want %q", tc.in, out, err, tc.want)
		}
	}
}
