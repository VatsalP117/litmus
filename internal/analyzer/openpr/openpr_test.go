package openpr

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/trace"
)

func diag(file string, code int, msg string) lang.Diagnostic {
	return lang.Diagnostic{File: file, Line: 1, Code: code, Message: msg}
}

func TestNewErrors(t *testing.T) {
	pass := &lang.CheckResult{Passed: true}
	failNoDetail := &lang.CheckResult{Output: "boom"}
	e1, e2 := diag("a.ts", 1, "x"), diag("b.ts", 2, "y")
	fail := func(ds ...lang.Diagnostic) *lang.CheckResult { return &lang.CheckResult{Diagnostics: ds} }
	shifted := e1
	shifted.Line = 40

	tests := []struct {
		name                string
		merged, head, other *lang.CheckResult
		fresh               []lang.Diagnostic
		proven              bool
	}{
		{"merge passes", pass, pass, pass, nil, false},
		{"both pass, merge fails", fail(e1), pass, pass, []lang.Diagnostic{e1}, true},
		{"error pre-exists on head (line shifted)", fail(shifted), fail(e1), pass, nil, false},
		{"error pre-exists on other PR", fail(e1), pass, fail(e1), nil, false},
		{"one new on top of pre-existing", fail(e1, e2), fail(e1), pass, []lang.Diagnostic{e2}, true},
		{"duplicate count grows", fail(e1, e1), fail(e1), fail(e1), []lang.Diagnostic{e1}, true},
		{"no details, both pass alone", failNoDetail, pass, pass, nil, true},
		{"no details, head broken", failNoDetail, failNoDetail, pass, nil, false},
		{"side broken without details", fail(e1), failNoDetail, pass, nil, false},
	}
	for _, tt := range tests {
		fresh, proven := NewErrors(tt.merged, tt.head, tt.other)
		if proven != tt.proven || !reflect.DeepEqual(fresh, tt.fresh) {
			t.Errorf("%s: got %v %v, want %v %v", tt.name, fresh, proven, tt.fresh, tt.proven)
		}
	}
}

func TestRank(t *testing.T) {
	prs := []core.PullRequest{
		{Number: 1, HeadSHA: "s1", Files: []string{"docs/x.md"}},
		{Number: 2, HeadSHA: "s2", Files: []string{"src/a.ts"}},     // same file
		{Number: 3, HeadSHA: "s3", Files: []string{"src/other.ts"}}, // same dir
		{Number: 4, HeadSHA: "head"},                                // the change itself
		{Number: 5},                                                 // no SHA
		{Number: 6, HeadSHA: "s6", Files: []string{"lib/z.ts"}},
	}
	got := Rank(prs, []string{"src/a.ts"}, "head")
	var nums []int
	for _, p := range got {
		nums = append(nums, p.Number)
	}
	if want := []int{2, 3, 6, 1}; !reflect.DeepEqual(nums, want) {
		t.Fatalf("rank = %v, want %v", nums, want)
	}
}

// fakeTS "typechecks" by rule: c.ts calling api.v1 fails once a.ts moved to v2.
type fakeTS struct{ calls int }

func (*fakeTS) Name() string                    { return "fake" }
func (*fakeTS) Capabilities() []lang.Capability { return []lang.Capability{lang.CapTypecheck} }
func (*fakeTS) Detect(context.Context, string) (*lang.ProjectInfo, error) {
	return &lang.ProjectInfo{}, nil
}
func (*fakeTS) Symbols(context.Context, lang.SymbolsRequest) (*lang.SymbolsResponse, error) {
	return nil, lang.ErrUnsupported
}
func (f *fakeTS) Typecheck(_ context.Context, dir string) (*lang.CheckResult, error) {
	f.calls++
	a, _ := os.ReadFile(filepath.Join(dir, "a.ts"))
	c, _ := os.ReadFile(filepath.Join(dir, "c.ts"))
	if strings.Contains(string(a), "v2") && strings.Contains(string(c), "v1") {
		return &lang.CheckResult{Output: "c.ts: v1 is gone", Diagnostics: []lang.Diagnostic{{
			File: "c.ts", Line: 1, Column: 1, Code: 2339, Message: "Property 'v1' does not exist.",
			Related: []lang.Location{{File: "a.ts", Line: 1, Column: 1, Message: "declared here"}},
		}}}, nil
	}
	return &lang.CheckResult{Passed: true}, nil
}
func (*fakeTS) RunTests(context.Context, string, []string) (*lang.TestResult, error) {
	return nil, lang.ErrUnsupported
}
func (*fakeTS) Mutate(context.Context, lang.MutateRequest) ([]lang.Mutant, error) {
	return nil, lang.ErrUnsupported
}
func (*fakeTS) ExecSnippet(context.Context, string, string) (*lang.ExecResult, error) {
	return nil, lang.ErrUnsupported
}

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	g := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	w := func(rel, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g("init", "-q", "-b", "main")
	w("a.ts", "export const api = { v1: 1 };\n")
	w("b.ts", "export const b = 1;\n")
	g("add", "-A")
	g("commit", "-q", "-m", "base")
	g("checkout", "-q", "-b", "uses-v1", "main")
	w("c.ts", "api.v1;\n")
	g("add", "-A")
	g("commit", "-q", "-m", "c uses v1")
	g("checkout", "-q", "-b", "docs", "main")
	w("b.ts", "export const b = 2;\n")
	g("commit", "-q", "-am", "unrelated")
	g("checkout", "-q", "-b", "clash", "main")
	w("a.ts", "export const api = { v3: 1 };\n")
	g("commit", "-q", "-am", "conflicting edit")
	g("checkout", "-q", "-b", "pr", "main")
	w("a.ts", "export const api = { v2: 1 };\n")
	g("commit", "-q", "-am", "rename v1 to v2")
	return dir
}

func TestRunFindsCollision(t *testing.T) {
	ctx := context.Background()
	repo := gitRepo(t)
	diffs, err := git.DiffMergeBase(ctx, repo, "main", "pr")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := git.NewPool(ctx, repo, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ts := &fakeTS{}
	rc := &analyzer.ReviewContext{
		RepoRoot: repo, BaseRef: "main", HeadRef: "pr", Diffs: diffs, Config: config.Default(),
		Lang: ts, Trace: trace.NewRecorder(), Worktrees: pool, Stats: &analyzer.Stats{},
		OpenPRs: RefSource{RepoDir: repo, Base: "main", Refs: []string{"docs", "uses-v1", "clash", "pr", "main"}},
	}
	fs, err := New().Run(ctx, rc)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 {
		t.Fatalf("findings: %+v", fs)
	}
	f := fs[0]
	if f.Grade != core.GradeProven || f.File != "a.ts" || f.StartLine != 1 || f.ID != "openpr:uses-v1:c.ts:2339" {
		t.Fatalf("finding: %+v", f)
	}
	if !strings.Contains(f.Proof, "c.ts:1:1 TS2339") || !strings.Contains(f.Proof, "typecheck head") {
		t.Errorf("proof: %s", f.Proof)
	}
	// docs, uses-v1 and clash were merged; "pr" is the head itself, "main" is contained.
	if got := rc.Stats.Snapshot().OpenPRsChecked; got != 3 {
		t.Errorf("open PRs checked = %d", got)
	}
	// head + 2 clean merges + uses-v1 alone; the conflict is never typechecked.
	if ts.calls != 4 {
		t.Errorf("typechecks = %d, want 4", ts.calls)
	}
	var conflict bool
	for _, e := range rc.Trace.Events {
		if e.Message == "text merge conflict" && e.Meta["pr"] == "clash" {
			conflict = true
		}
	}
	if !conflict {
		t.Error("text conflict with clash not traced")
	}
}

func TestRunSkipsWithoutSource(t *testing.T) {
	rc := &analyzer.ReviewContext{Config: config.Default(), Trace: trace.NewRecorder()}
	fs, err := New().Run(context.Background(), rc)
	if err != nil || fs != nil {
		t.Fatalf("got %v %v", fs, err)
	}
}
