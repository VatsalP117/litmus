package aislop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/trace"
)

func TestToFinding(t *testing.T) {
	tests := []struct {
		name      string
		sig       lang.SlopSignal
		ok        bool
		grade     core.EvidenceGrade
		severity  core.Severity
		id        string
		replaces  bool
		suggested string
	}{
		{
			name: "unknown api is proven, fix on the same line becomes an applicable suggestion",
			sig: lang.SlopSignal{Kind: lang.SlopUnknownAPI, File: "src/a.ts", Line: 3, EndLine: 3, Symbol: "timout",
				Message: "m", Evidence: "TS2353", Related: &lang.Location{File: "node_modules/x/index.d.ts", Line: 2},
				Fix: &lang.SlopFix{StartLine: 3, EndLine: 3, Replacement: "x({ timeout: 1 })"}},
			ok: true, grade: core.GradeProven, severity: core.SeverityHigh, id: "aislop:unknown_api:src/a.ts:timout@3",
			replaces: true, suggested: "x({ timeout: 1 })",
		},
		{
			name: "skip is observed and keyed by test title",
			sig:  lang.SlopSignal{Kind: lang.SlopSkipAdded, File: "t/a.test.ts", Line: 9, EndLine: 9, Symbol: "caps"},
			ok:   true, grade: core.GradeObserved, severity: core.SeverityHigh, id: "aislop:skip_added:t/a.test.ts:caps",
		},
		{
			name: "a fix that does not cover the finding's lines is not applicable",
			sig: lang.SlopSignal{Kind: lang.SlopSkipAdded, File: "t/a.test.ts", Line: 9, EndLine: 12, Symbol: "x",
				Fix: &lang.SlopFix{StartLine: 9, EndLine: 9, Replacement: "it("}},
			ok: true, grade: core.GradeObserved, severity: core.SeverityHigh, id: "aislop:skip_added:t/a.test.ts:x",
		},
		{
			name: "reinvented utility suggests the import",
			sig: lang.SlopSignal{Kind: lang.SlopReinventedUtility, File: "src/b.ts", Line: 1, EndLine: 4, Symbol: "toSlug",
				Evidence: "normalized AST ...\nimport { slugify } from \"../lib/strings.js\";"},
			ok: true, grade: core.GradeObserved, severity: core.SeverityLow, id: "aislop:reinvented_utility:src/b.ts:toSlug",
			suggested: `import { slugify } from "../lib/strings.js";`,
		},
		{
			name: "catches are keyed by line",
			sig:  lang.SlopSignal{Kind: lang.SlopSwallowedError, File: "src/c.ts", Line: 7},
			ok:   true, grade: core.GradeObserved, severity: core.SeverityMedium, id: "aislop:swallowed_error:src/c.ts:@7",
		},
		{name: "unknown kinds are dropped", sig: lang.SlopSignal{Kind: "vibes", File: "a.ts", Line: 1}},
		{name: "signals without a location are dropped", sig: lang.SlopSignal{Kind: lang.SlopSkipAdded, File: "a.ts"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, ok := toFinding(tc.sig)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if !ok {
				return
			}
			if f.Grade != tc.grade || f.Severity != tc.severity || f.ID != tc.id || f.Analyzer != Name {
				t.Errorf("got %s/%s %q (%s), want %s/%s %q", f.Grade, f.Severity, f.ID, f.Analyzer, tc.grade, tc.severity, tc.id)
			}
			if f.ReplacesLines != tc.replaces || f.Suggestion != tc.suggested {
				t.Errorf("suggestion = %q (replaces %v), want %q (replaces %v)", f.Suggestion, f.ReplacesLines, tc.suggested, tc.replaces)
			}
			if f.EndLine < f.StartLine {
				t.Errorf("range %d-%d", f.StartLine, f.EndLine)
			}
		})
	}
}

// fakeSlop records the request and returns canned signals.
type fakeSlop struct {
	req     lang.SlopRequest
	signals []lang.SlopSignal
}

func (f *fakeSlop) Name() string                    { return "fake" }
func (f *fakeSlop) Capabilities() []lang.Capability { return []lang.Capability{lang.CapSlop} }
func (f *fakeSlop) Detect(context.Context, string) (*lang.ProjectInfo, error) {
	return &lang.ProjectInfo{}, nil
}
func (f *fakeSlop) Symbols(context.Context, lang.SymbolsRequest) (*lang.SymbolsResponse, error) {
	return nil, lang.ErrUnsupported
}
func (f *fakeSlop) Typecheck(context.Context, string) (*lang.CheckResult, error) {
	return nil, lang.ErrUnsupported
}
func (f *fakeSlop) RunTests(context.Context, string, []string) (*lang.TestResult, error) {
	return nil, lang.ErrUnsupported
}
func (f *fakeSlop) Mutate(context.Context, lang.MutateRequest) ([]lang.Mutant, error) {
	return nil, lang.ErrUnsupported
}
func (f *fakeSlop) ExecSnippet(context.Context, string, string) (*lang.ExecResult, error) {
	return nil, lang.ErrUnsupported
}
func (f *fakeSlop) SlopScan(_ context.Context, req lang.SlopRequest) (*lang.SlopResult, error) {
	f.req = req
	return &lang.SlopResult{Signals: f.signals}, nil
}

func gitT(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestRunSendsBaseSourcesAndAddedLines(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, text string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("t/a.test.ts", "it('a', () => {});\nit('b', () => {});\n")
	gitT(t, dir, "init", "-q", "-b", "main")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "base")
	gitT(t, dir, "checkout", "-q", "-b", "pr")
	write("t/a.test.ts", "it('a', () => {});\nit.skip('b', () => {});\n")
	write("src/new.ts", "export const x = 1;\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "pr")

	ctx := context.Background()
	diffs, err := git.DiffMergeBase(ctx, dir, "main", "pr")
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeSlop{signals: []lang.SlopSignal{
		{Kind: lang.SlopSkipAdded, File: "t/a.test.ts", Line: 2, EndLine: 2, Symbol: "b"},
		{Kind: "made_up", File: "t/a.test.ts", Line: 1},
	}}
	rc := &analyzer.ReviewContext{RepoRoot: dir, BaseRef: "main", HeadRef: "pr", Diffs: diffs, Lang: fake, Trace: trace.NewRecorder()}
	fs, err := New().Run(ctx, rc)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 || fs[0].ID != "aislop:skip_added:t/a.test.ts:b" {
		t.Fatalf("findings = %+v", fs)
	}
	byPath := map[string]lang.SlopFile{}
	for _, f := range fake.req.Files {
		byPath[f.Path] = f
	}
	tf := byPath["t/a.test.ts"]
	if tf.BaseSrc == nil || *tf.BaseSrc != "it('a', () => {});\nit('b', () => {});\n" {
		t.Errorf("base src = %v", tf.BaseSrc)
	}
	if len(tf.ChangedLines) != 1 || tf.ChangedLines[0] != 2 {
		t.Errorf("changed lines = %v", tf.ChangedLines)
	}
	if nf := byPath["src/new.ts"]; nf.BaseSrc != nil || len(nf.ChangedLines) != 1 {
		t.Errorf("new file = %+v", nf)
	}
	if fake.req.RepoRoot != dir {
		t.Errorf("repo root = %q", fake.req.RepoRoot)
	}
}
