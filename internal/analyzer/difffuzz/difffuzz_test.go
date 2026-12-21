package difffuzz_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/difffuzz"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/engine"
)

// TestPhase3DiffFuzzCatchesEdgeCaseCrashAndShrinks verifies the Phase 3 Done Oracle:
// - base handles empty string / empty array safely
// - head introduces an edge-case crash (throws TypeError / RangeError on empty string)
// - difffuzz deterministically catches the crash across base vs head worktrees,
//   shrinks to minimal failing input (""), and stamps GradeProven without LLM keys.
func TestPhase3DiffFuzzCatchesEdgeCaseCrashAndShrinks(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	run("init", "-b", "main")
	run("config", "user.email", "test@litmus.dev")
	run("config", "user.name", "Litmus Test")

	write("src/normalize.ts", `export function normalizeSlug(input: string): string {
  const trimmed = input.trim().toLowerCase();
  if (!trimmed) {
    return "default";
  }
  return trimmed.replace(/\s+/g, "-");
}
`)
	run("add", ".")
	run("commit", "-m", "base safe normalizeSlug")

	// PR branch removes the empty-input guard and throws on empty/blank input!
	run("checkout", "-b", "feat-strict-slug")
	write("src/normalize.ts", `export function normalizeSlug(input: string): string {
  const parts = input.trim().toLowerCase().match(/[a-z0-9]+/g);
  if (!parts) {
    throw new TypeError("Cannot read properties of null (reading 'join')");
  }
  return parts.join("-");
}
`)
	run("add", ".")
	run("commit", "-m", "refactor normalizeSlug with edge-case crash on blank input")

	cfg := config.Default()
	cfg.Analyzers.Invariants.Enabled = false
	cfg.Analyzers.OpenPR.Enabled = false
	cfg.Analyzers.Mutation.Enabled = false
	cfg.Analyzers.LLMReview.Enabled = false
	cfg.Analyzers.DiffFuzz.Enabled = true
	cfg.Analyzers.DiffFuzz.InputsPerFn = 20

	report, _, err := engine.Run(context.Background(), engine.Options{
		RepoRoot:  repo,
		BaseRef:   "main",
		HeadRef:   "HEAD",
		Config:    &cfg,
		Analyzers: []analyzer.Analyzer{difffuzz.New()},
	})
	if err != nil {
		t.Fatalf("engine.Run error: %v", err)
	}

	if report.Stats.FuzzInputsRun == 0 {
		t.Fatalf("expected FuzzInputsRun > 0, got 0")
	}
	if len(report.Findings) != 1 {
		t.Fatalf("expected 1 GradeProven difffuzz finding, got %d: %+v", len(report.Findings), report.Findings)
	}
	f := report.Findings[0]
	if f.Grade != core.GradeProven {
		t.Fatalf("expected GradeProven, got %s", f.Grade.String())
	}
	if f.Analyzer != "difffuzz" || f.File != "src/normalize.ts" {
		t.Fatalf("unexpected finding metadata: %+v", f)
	}
	if !strings.Contains(f.Proof, `normalizeSlug("")`) {
		t.Fatalf("expected shrunk minimal counterexample normalizeSlug(\"\") in proof, got %q", f.Proof)
	}
	if !strings.Contains(f.Proof, "THROWS") {
		t.Fatalf("expected THROWS in proof, got %q", f.Proof)
	}
}
