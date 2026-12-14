package verifier

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/trace"
)

func writeRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, c := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRepoFS(t *testing.T) {
	dir := writeRepo(t, map[string]string{
		"src/a.ts":            "line1\nrequireAuth(req)\nline3\n",
		"node_modules/x/y.ts": "requireAuth\n",
		"src/nested/b.ts":     "nothing\n",
	})
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s3cret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "src", "link")); err != nil {
		t.Fatal(err)
	}
	r := RepoFS{Root: dir}

	got, err := r.ReadFile("src/a.ts", 2, 2)
	if err != nil || !strings.Contains(got, "2  requireAuth(req)") || strings.Contains(got, "line1") {
		t.Fatalf("read range: %q %v", got, err)
	}
	for _, bad := range []string{"../x", "/etc/passwd", "src/link", "src/../../x"} {
		if _, err := r.ReadFile(bad, 1, 0); err == nil {
			t.Errorf("ReadFile(%q) must fail", bad)
		}
	}
	g, err := r.Grep(context.Background(), `requireAuth`, ".")
	if err != nil || !strings.Contains(g, "src/a.ts:2:") || strings.Contains(g, "node_modules") {
		t.Fatalf("grep: %q %v", g, err)
	}
	if _, err := r.Grep(context.Background(), `(`, "."); err == nil {
		t.Fatal("bad regexp must fail")
	}
	l, err := r.ListDir("src")
	if err != nil || !strings.Contains(l, "nested/") || !strings.Contains(l, "a.ts") {
		t.Fatalf("list: %q %v", l, err)
	}
}

// fakeSkepticLLM stands in for a model: it reads the flagged file with the
// read_file tool, then drops the finding only if the code does no
// state-changing billing work. Test-only behavior; production uses a real model.
type fakeSkepticLLM struct {
	mu    sync.Mutex
	calls int
	fail  error
}

func (f *fakeSkepticLLM) Name() string { return "fake" }
func (f *fakeSkepticLLM) Complete(_ context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role == "user" {
		file := between(last.Content, "File: ", " (")
		return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{ID: "t1", Name: "read_file", Input: map[string]any{"path": file}}}}, nil
	}
	if strings.Contains(last.Content, "billingService.") {
		return &llm.CompletionResponse{Content: `{"verdict":"keep","reason":"mutates billing state without auth"}`}, nil
	}
	return &llm.CompletionResponse{Content: "```json\n{\"verdict\":\"drop\",\"reason\":\"static public liveness response\"}\n```"}, nil
}

func between(s, a, b string) string {
	i := strings.Index(s, a)
	if i < 0 {
		return ""
	}
	s = s[i+len(a):]
	if j := strings.Index(s, b); j >= 0 {
		return s[:j]
	}
	return s
}

func TestPipelineVerify(t *testing.T) {
	dir := writeRepo(t, map[string]string{
		"refund.ts": "export function handleRefund(req) { return billingService.refund(1, 2); }\n",
		"health.ts": "export function handleHealth() { return { ok: true }; }\n",
	})
	findings := []core.Finding{
		{ID: "refund", File: "refund.ts", StartLine: 1, Grade: core.GradeObserved, Severity: core.SeverityHigh, Confidence: 1},
		{ID: "health", File: "health.ts", StartLine: 1, Grade: core.GradeObserved, Severity: core.SeverityHigh, Confidence: 1},
		{ID: "proven", File: "x.ts", StartLine: 9, Grade: core.GradeProven, Severity: core.SeverityLow},
		{ID: "llm", File: "health.ts", StartLine: 3, Grade: core.GradeInferred, Severity: core.SeverityLow},
	}

	tests := []struct {
		name        string
		llm         *fakeSkepticLLM
		noSkeptic   bool
		wantKept    []string
		wantRejects []string
		wantUnver   []string
	}{
		{
			name:        "skeptic keeps refund, drops health and the unbacked inference",
			llm:         &fakeSkepticLLM{},
			wantKept:    []string{"proven", "refund"},
			wantRejects: []string{"health", "llm"},
		},
		{
			name:        "llm failure: observed stands, inferred fails closed",
			llm:         &fakeSkepticLLM{fail: llm.ErrBudgetExceeded},
			wantKept:    []string{"proven", "health", "refund"},
			wantRejects: []string{"llm"},
			wantUnver:   []string{"health", "refund"},
		},
		{
			name:        "no skeptic configured",
			noSkeptic:   true,
			wantKept:    []string{"proven", "health", "refund"},
			wantRejects: []string{"llm"},
			wantUnver:   []string{"health", "refund"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := trace.NewRecorder()
			p := &Pipeline{Workers: 2, Trace: rec}
			if !tt.noSkeptic {
				p.Skeptic = &Skeptic{LLM: tt.llm, Repo: RepoFS{Root: dir}, MaxTurns: 4, Trace: rec}
			}
			kept, dropped, err := p.Verify(context.Background(), findings, 5)
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(kept); got != strings.Join(tt.wantKept, ",") {
				t.Fatalf("kept %s, want %v", got, tt.wantKept)
			}
			if dropped != len(findings)-len(kept) {
				t.Fatalf("dropped = %d", dropped)
			}
			var rej []string
			for _, r := range p.Rejections() {
				rej = append(rej, r.Finding.ID)
				if r.Reason == "" {
					t.Errorf("rejection without reason: %+v", r)
				}
			}
			if strings.Join(sorted(rej), ",") != strings.Join(tt.wantRejects, ",") {
				t.Fatalf("rejections %v, want %v", rej, tt.wantRejects)
			}
			if strings.Join(sorted(p.Unverified()), ",") != strings.Join(tt.wantUnver, ",") {
				t.Fatalf("unverified %v, want %v", p.Unverified(), tt.wantUnver)
			}
			for _, f := range kept {
				for _, orig := range findings {
					if orig.ID == f.ID && orig.Grade != f.Grade {
						t.Fatalf("grade of %s changed from %v to %v", f.ID, orig.Grade, f.Grade)
					}
				}
			}
			if tt.llm != nil && tt.llm.fail == nil && tt.llm.calls != 6 {
				// 3 non-proven findings x (tool turn + verdict turn); PROVEN never reaches the Skeptic.
				t.Fatalf("llm calls = %d, want 6", tt.llm.calls)
			}
		})
	}
}

func TestSkepticRejectsUnknownVerdict(t *testing.T) {
	s := &Skeptic{LLM: verdictLLM(`{"verdict":"maybe"}`), Repo: RepoFS{Root: t.TempDir()}, MaxTurns: 2}
	if _, err := s.Review(context.Background(), core.Finding{ID: "x"}); err == nil {
		t.Fatal("want error for unknown verdict")
	}
	s.LLM = verdictLLM("I think it's fine")
	if _, err := s.Review(context.Background(), core.Finding{ID: "x"}); err == nil {
		t.Fatal("want error for missing JSON")
	}
}

type verdictLLM string

func (v verdictLLM) Name() string { return "v" }
func (v verdictLLM) Complete(context.Context, llm.CompletionRequest) (*llm.CompletionResponse, error) {
	return &llm.CompletionResponse{Content: string(v)}, nil
}

func ids(fs []core.Finding) string {
	var out []string
	for _, f := range fs {
		out = append(out, f.ID)
	}
	return strings.Join(out, ",")
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func TestFindingPromptByGrade(t *testing.T) {
	tests := []struct {
		grade core.EvidenceGrade
		want  string
		not   string
	}{
		{core.GradeInferred, "pre-existing siblings", "accurate as a statistic"},
		{core.GradeObserved, "accurate as a statistic", "drafted by an LLM reviewer"},
	}
	for _, tt := range tests {
		t.Run(tt.grade.String(), func(t *testing.T) {
			p := findingPrompt(core.Finding{Grade: tt.grade, File: "a.ts", StartLine: 1, Title: "x"}, []string{"a.ts", "b.ts"})
			if !strings.Contains(p, tt.want) || strings.Contains(p, tt.not) {
				t.Fatalf("prompt for %s:\n%s", tt.grade, p)
			}
		})
	}
}

// dupLLM keeps every finding; for prompts that list overlapping findings it
// answers duplicate_of with the ID after "- ID " (or a bogus ID when bogus).
type dupLLM struct{ bogus bool }

func (dupLLM) Name() string { return "dup" }
func (d dupLLM) Complete(_ context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	prompt := req.Messages[len(req.Messages)-1].Content
	id := between(prompt, "- ID ", " [")
	if id == "" {
		return &llm.CompletionResponse{Content: `{"verdict":"keep","reason":"real"}`}, nil
	}
	if d.bogus {
		id = "not-shown"
	}
	return &llm.CompletionResponse{Content: `{"verdict":"keep","reason":"same as the aislop finding","duplicate_of":"` + id + `"}`}, nil
}

func TestPipelineDropsSkepticJudgedDuplicates(t *testing.T) {
	findings := []core.Finding{
		{ID: "aislop", File: "t.ts", StartLine: 5, EndLine: 8, Grade: core.GradeObserved, Severity: core.SeverityMedium},
		{ID: "llm-dup", File: "t.ts", StartLine: 6, EndLine: 7, Grade: core.GradeInferred, Severity: core.SeverityMedium},
		{ID: "llm-elsewhere", File: "t.ts", StartLine: 30, Grade: core.GradeInferred, Severity: core.SeverityLow},
	}
	tests := []struct {
		name     string
		bogus    bool
		wantKept string
	}{
		{"named duplicate dropped", false, "aislop,llm-elsewhere"},
		{"unknown duplicate_of ignored", true, "aislop,llm-dup,llm-elsewhere"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Pipeline{Workers: 2, Skeptic: &Skeptic{LLM: dupLLM{bogus: tt.bogus}, Repo: RepoFS{Root: t.TempDir()}, MaxTurns: 2}}
			kept, _, err := p.Verify(context.Background(), findings, 10)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, f := range kept {
				ids = append(ids, f.ID)
			}
			sort.Strings(ids)
			if strings.Join(ids, ",") != tt.wantKept {
				t.Fatalf("kept %v, want %s (rejections %+v)", ids, tt.wantKept, p.Rejections())
			}
		})
	}
}

func TestFindingPromptListsChangedFilesForInferred(t *testing.T) {
	changed := []string{"src/array/maxBy.ts", "src/array/minBy.ts"}
	inf := findingPrompt(core.Finding{Grade: core.GradeInferred, File: "src/array/minBy.ts", StartLine: 71}, changed)
	if !strings.Contains(inf, "Files changed by this pull request") || !strings.Contains(inf, "src/array/maxBy.ts, src/array/minBy.ts") {
		t.Fatalf("INFERRED prompt lacks changed files:\n%s", inf)
	}
	obs := findingPrompt(core.Finding{Grade: core.GradeObserved, File: "a.ts", StartLine: 1}, changed)
	if strings.Contains(obs, "Files changed by this pull request") {
		t.Fatalf("OBSERVED prompt should not carry the convention note:\n%s", obs)
	}
	if !strings.Contains(skepticSystemPrompt, "never the convention") {
		t.Fatal("system prompt lost the changed-files rule")
	}
}
