package fixer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/evalcase"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/review"
)

func TestReplaceLines(t *testing.T) {
	src := "a\nb\nc\n"
	tests := []struct {
		start, end int
		repl, want string
		err        bool
	}{
		{2, 2, "B", "a\nB\nc\n", false},
		{1, 2, "x\ny\nz", "x\ny\nz\nc\n", false},
		{3, 3, "C\n", "a\nb\nC\n", false},
		{0, 1, "x", "", true},
		{3, 4, "x", "", true},
	}
	for _, tc := range tests {
		got, err := ReplaceLines(src, tc.start, tc.end, tc.repl)
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("ReplaceLines(%d-%d, %q) = %q, %v; want %q", tc.start, tc.end, tc.repl, got, err, tc.want)
		}
	}
	if got, _ := ReplaceLines("a\nb", 2, 2, "B"); got != "a\nB" {
		t.Errorf("no trailing newline: %q", got)
	}
}

func TestCheckPath(t *testing.T) {
	for p, ok := range map[string]bool{
		"src/a.ts": true, "test/a.test.ts": true,
		"../x.ts": false, "/etc/passwd": false, "src/../../x": false, "": false,
		"node_modules/x/index.js": false, ".github/workflows/ci.yml": false, ".git/config": false,
		"sub/.litmus.yaml": false, "./src/a.ts": false,
	} {
		if err := checkPath(p); (err == nil) != ok {
			t.Errorf("checkPath(%q) = %v, want ok=%v", p, err, ok)
		}
	}
}

func TestParseDraft(t *testing.T) {
	tests := []struct {
		name, reply, err string
		files            []string
	}{
		{name: "fenced json", reply: "Here:\n```json\n{\"summary\":\"pin the boundary\",\"files\":[{\"path\":\"test/p.test.ts\",\"content\":\"x\"}]}\n```",
			files: []string{"test/p.test.ts"}},
		{name: "bare json, finding file", reply: `{"summary":"s","files":[{"path":"src/p.ts","content":"y"}]}`, files: []string{"src/p.ts"}},
		{name: "unrelated source file", reply: `{"files":[{"path":"src/other.ts","content":"y"}]}`, err: "neither"},
		{name: "escape", reply: `{"files":[{"path":"../p.ts","content":"y"}]}`, err: "clean relative"},
		{name: "suppression", reply: `{"files":[{"path":"src/p.ts","content":"// @ts-ignore\nx"}]}`, err: "suppression"},
		{name: "too many", reply: `{"files":[{"path":"a.test.ts"},{"path":"b.test.ts"},{"path":"c.test.ts"},{"path":"d.test.ts"}]}`, err: "4 files"},
		{name: "prose", reply: "I would change line 3.", err: "not the requested JSON"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := ParseDraft(tc.reply, "src/p.ts")
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range tc.files {
				if _, ok := c.Files[f]; !ok || c.Source != "llm" {
					t.Errorf("candidate = %+v", c)
				}
			}
		})
	}
}

func TestReproduces(t *testing.T) {
	f := core.Finding{ID: "a:1", Analyzer: "aislop", File: "x.ts", Title: "T"}
	for _, tc := range []struct {
		r    core.Finding
		want bool
	}{
		{core.Finding{ID: "a:1", Analyzer: "aislop"}, true},
		{core.Finding{ID: "a:2", Analyzer: "aislop", File: "x.ts", Title: "T"}, true},
		{core.Finding{ID: "a:2", Analyzer: "aislop", File: "x.ts", Title: "U"}, false},
		{core.Finding{ID: "a:1", Analyzer: "mutation"}, false},
	} {
		if got := Reproduces(tc.r, f); got != tc.want {
			t.Errorf("Reproduces(%+v) = %v", tc.r, got)
		}
	}
}

// ----------------------------------------------------------- integration

func requirePlugin(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	if _, err := os.Stat(filepath.Join(root, "plugins", "lang-ts", "dist", "index.js")); err != nil {
		t.Skip("plugins/lang-ts not built")
	}
}

func trap(t *testing.T, name string) *evalcase.Repo {
	t.Helper()
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	c, err := evalcase.LoadCase(filepath.Join(root, "evals", "traps", name))
	if err != nil {
		t.Fatal(err)
	}
	r, err := evalcase.Materialize(context.Background(), c, filepath.Join(t.TempDir(), "repo"), evalcase.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// findingFor reviews the trap (no LLM) and returns the raw finding whose ID has prefix.
func findingFor(t *testing.T, r *evalcase.Repo, prefix string) core.Finding {
	t.Helper()
	res, err := review.Run(context.Background(), review.Options{
		RepoDir: r.Dir, Base: r.BaseSHA, Head: r.HeadSHA, MergeBase: true, NoLLM: true,
		TracePath: filepath.Join(t.TempDir(), "trace.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Raw {
		if strings.HasPrefix(f.ID, prefix) {
			return f
		}
	}
	t.Fatalf("no finding %s* in %+v", prefix, res.Raw)
	return core.Finding{}
}

func TestFixAppliesAndVerifiesASuggestion(t *testing.T) {
	requirePlugin(t)
	r := trap(t, "ai-slop-client")
	f := findingFor(t, r, "aislop:unknown_api:src/api/posts.ts:timout@")
	res, err := Fix(context.Background(), Options{RepoDir: r.Dir, Base: r.BaseSHA, Head: r.HeadSHA, Finding: f})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Fixed || res.Winner.Source != "suggestion" {
		t.Fatalf("not fixed: %+v", res.Attempts)
	}
	w := res.Winner
	if !strings.Contains(w.Diff, "-const client = createClient({ baseUrl: \"https://api.example.com\", timout: 5_000 });") ||
		!strings.Contains(w.Diff, "+const client = createClient({ baseUrl: \"https://api.example.com\", timeout: 5_000 });") {
		t.Errorf("diff:\n%s", w.Diff)
	}
	names := map[string]bool{}
	for _, c := range w.Checks {
		names[c.Name] = c.OK
	}
	if !names["typecheck"] || !names["re-check"] || len(w.Checks) != 3 {
		t.Errorf("checks = %+v", w.Checks)
	}
	// The patched commit sits on top of head, and the user's checkout is untouched.
	out, err := exec.Command("git", "-C", r.Dir, "rev-parse", w.Commit+"^").Output()
	if err != nil || strings.TrimSpace(string(out)) != r.HeadSHA {
		t.Errorf("parent of fix = %q (%v), want head %s", out, err, r.HeadSHA)
	}
	if src, _ := os.ReadFile(filepath.Join(r.Dir, "src/api/posts.ts")); !strings.Contains(string(src), "timout") {
		t.Error("the working tree was modified")
	}
}

func TestFixRejectsAPatchThatDoesNotResolveTheFinding(t *testing.T) {
	requirePlugin(t)
	r := trap(t, "ai-slop-client")
	f := findingFor(t, r, "aislop:unknown_api:src/api/posts.ts:timout@")
	// A "fix" that renames the option to another undeclared one.
	f.Suggestion = `const client = createClient({ baseUrl: "https://api.example.com", time_out: 5_000 });`
	res, err := Fix(context.Background(), Options{RepoDir: r.Dir, Base: r.BaseSHA, Head: r.HeadSHA, Finding: f})
	if err != nil {
		t.Fatal(err)
	}
	if res.Fixed || len(res.Attempts) != 1 || !strings.Contains(res.Attempts[0].Reason, "new type error") {
		t.Fatalf("attempts = %+v", res.Attempts)
	}
}

// scriptedLLM returns canned replies in order and records the prompts.
type scriptedLLM struct {
	mu      sync.Mutex
	replies []string
	prompts []string
}

func (s *scriptedLLM) Name() string                  { return "scripted" }
func (s *scriptedLLM) ModelFor(llm.ModelTier) string { return "claude-sonnet-4-6" }
func (s *scriptedLLM) Complete(_ context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prompts = append(s.prompts, req.Messages[len(req.Messages)-1].Content)
	r := s.replies[0]
	s.replies = s.replies[1:]
	return &llm.CompletionResponse{Content: r, Model: "scripted", Usage: llm.Usage{InputTokens: 100, OutputTokens: 100}}, nil
}

const boundaryTest = `import assert from "node:assert/strict";
import { test } from "node:test";
import { orderTotal } from "../src/pricing";

test("the bulk discount starts at exactly $100", () => {
  assert.equal(orderTotal({ subtotal: 100, items: 1 }), %s);
});
`

func TestFixWithLLMDraftsLearnsFromRejection(t *testing.T) {
	requirePlugin(t)
	r := trap(t, "weak-tests")
	f := findingFor(t, r, "mutation:src/pricing.ts:10:flip_comparison")
	js := func(v string) string {
		content := strings.ReplaceAll(strings.ReplaceAll(strings.Replace(boundaryTest, "%s", v, 1), `"`, `\"`), "\n", `\n`)
		return "```json\n{\"summary\":\"pin the $100 boundary\",\"files\":[{\"path\":\"test/pricing.boundary.test.ts\",\"content\":\"" + content + "\"}]}\n```"
	}
	llmStub := &scriptedLLM{replies: []string{js("100"), js("90")}} // first is wrong: 100 gets 10% off
	res, err := Fix(context.Background(), Options{RepoDir: r.Dir, Base: r.BaseSHA, Head: r.HeadSHA, Finding: f,
		Provider: llmStub, MaxLLMAttempts: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Fixed || len(res.Attempts) != 2 {
		t.Fatalf("attempts = %+v", res.Attempts)
	}
	if a := res.Attempts[0]; a.OK || !strings.Contains(a.Reason, "related tests fail") {
		t.Errorf("first attempt = %+v", a)
	}
	if !strings.Contains(llmStub.prompts[1], "was rejected: related tests fail") {
		t.Errorf("second prompt lacks the rejection:\n%s", llmStub.prompts[1])
	}
	w := res.Winner
	if w.Source != "llm" || !strings.Contains(w.Diff, "+++ b/test/pricing.boundary.test.ts") {
		t.Errorf("winner = %+v", w)
	}
	var recheck string
	for _, c := range w.Checks {
		if c.Name == "re-check" {
			recheck = c.Detail
		}
	}
	if !strings.Contains(recheck, "no longer reports it") {
		t.Errorf("re-check = %q", recheck)
	}
}

func TestFixWithoutCandidates(t *testing.T) {
	_, err := Fix(context.Background(), Options{RepoDir: t.TempDir(), Finding: core.Finding{Analyzer: "aislop"}})
	if err != ErrNoCandidate {
		t.Fatalf("err = %v", err)
	}
}
