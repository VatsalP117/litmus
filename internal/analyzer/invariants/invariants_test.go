package invariants

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/trace"
)

func sym(file, name string, guards ...string) lang.SymbolInfo {
	return lang.SymbolInfo{File: file, Name: name, Exported: true, Guards: guards, Calls: guards, StartLine: 1, EndLine: 5}
}

func authed(n int) []lang.SymbolInfo {
	var out []lang.SymbolInfo
	for i := 0; i < n; i++ {
		out = append(out, sym("r/"+string(rune('a'+i))+".ts", "h", "requireAuth"))
	}
	return out
}

func TestMine(t *testing.T) {
	refund := sym("r/refund.ts", "handleRefund")
	tests := []struct {
		name       string
		changed    []lang.SymbolInfo
		base       []lang.SymbolInfo
		support    int
		confidence float64
		want       []string // "file:kind:pattern"
	}{
		{
			name:    "5/5 baseline flags missing guard",
			changed: []lang.SymbolInfo{refund},
			base:    authed(5), support: 4, confidence: 0.85,
			want: []string{"r/refund.ts:guard:requireAuth"},
		},
		{
			name:    "5/6 baseline is below 0.85",
			changed: []lang.SymbolInfo{refund},
			base:    append(authed(5), sym("r/health.ts", "h")), support: 4, confidence: 0.85,
			want: nil,
		},
		{
			name:    "support threshold",
			changed: []lang.SymbolInfo{refund},
			base:    authed(3), support: 4, confidence: 0.5,
			want: nil,
		},
		{
			name:    "compliant change is quiet",
			changed: []lang.SymbolInfo{sym("r/new.ts", "h", "requireAuth")},
			base:    authed(5), support: 4, confidence: 0.85,
			want: nil,
		},
		{
			name:    "guard called too late still deviates once",
			changed: []lang.SymbolInfo{{File: "r/late.ts", Name: "h", Exported: true, Calls: []string{"requireAuth"}}},
			base:    authed(5), support: 4, confidence: 0.85,
			want: []string{"r/late.ts:guard:requireAuth"},
		},
		{
			name:    "empty baseline",
			changed: []lang.SymbolInfo{refund},
			support: 1, confidence: 0.5,
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			devs := Mine(tt.changed, Baseline{Dir: "r", Members: tt.base}, tt.support, tt.confidence)
			var got []string
			for _, d := range devs {
				got = append(got, d.Symbol.File+":"+string(d.Pattern.Kind)+":"+d.Pattern.Name)
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// fakeLang answers Symbols from a fixed table, recording requests.
type fakeLang struct {
	syms []lang.SymbolInfo
	reqs []lang.SymbolsRequest
}

func (f *fakeLang) Name() string                    { return "fake" }
func (f *fakeLang) Capabilities() []lang.Capability { return []lang.Capability{lang.CapSymbols} }
func (f *fakeLang) Detect(context.Context, string) (*lang.ProjectInfo, error) {
	return &lang.ProjectInfo{}, nil
}
func (f *fakeLang) Symbols(_ context.Context, req lang.SymbolsRequest) (*lang.SymbolsResponse, error) {
	f.reqs = append(f.reqs, req)
	want := map[string]bool{}
	for _, p := range append(req.ChangedFiles, req.SiblingFiles...) {
		want[p] = true
	}
	var out []lang.SymbolInfo
	for _, s := range f.syms {
		if want[s.File] {
			out = append(out, s)
		}
	}
	return &lang.SymbolsResponse{Symbols: out}, nil
}
func (f *fakeLang) Typecheck(context.Context, string) (*lang.CheckResult, error) { return nil, nil }
func (f *fakeLang) RunTests(context.Context, string, []string) (*lang.TestResult, error) {
	return nil, nil
}
func (f *fakeLang) Mutate(context.Context, lang.MutateRequest) ([]lang.Mutant, error) {
	return nil, nil
}
func (f *fakeLang) ExecSnippet(context.Context, string, string) (*lang.ExecResult, error) {
	return nil, nil
}

func TestRunExcludesChangedFilesFromBaseline(t *testing.T) {
	dir := t.TempDir()
	files := []string{"a.ts", "b.ts", "c.ts", "d.ts", "e.ts", "refund.ts", "health.ts", "x.test.ts", "notes.md"}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, "src", f), []byte("//"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fl := &fakeLang{}
	for _, f := range []string{"a", "b", "c", "d", "e"} {
		fl.syms = append(fl.syms, sym("src/"+f+".ts", "handle_"+f, "requireAuth"))
	}
	fl.syms = append(fl.syms,
		sym("src/refund.ts", "handleRefund"),
		sym("src/health.ts", "handleHealth"),
		lang.SymbolInfo{File: "src/refund.ts", Name: "helper", Exported: false},
	)
	rc := &analyzer.ReviewContext{
		RepoRoot: dir,
		Config:   config.Default(),
		Lang:     fl,
		Trace:    trace.NewRecorder(),
		Diffs: []core.FileDiff{
			{Path: "src/refund.ts", IsNew: true},
			{Path: "src/health.ts", IsNew: true},
		},
	}
	findings, err := New().Run(context.Background(), rc)
	if err != nil {
		t.Fatal(err)
	}
	if len(fl.reqs) != 1 || strings.Join(fl.reqs[0].SiblingFiles, ",") != "src/a.ts,src/b.ts,src/c.ts,src/d.ts,src/e.ts" {
		t.Fatalf("sibling files: %+v", fl.reqs)
	}
	if len(findings) != 2 {
		t.Fatalf("want 2 findings, got %+v", findings)
	}
	for _, f := range findings {
		if f.Grade != core.GradeObserved || f.Analyzer != Name || f.Confidence != 1 {
			t.Errorf("finding: %+v", f)
		}
		if !strings.Contains(f.Proof, "5/5") {
			t.Errorf("proof must carry the exact ratio: %s", f.Proof)
		}
	}
}
