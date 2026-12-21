package openpr_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/openpr"
	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/engine"
)

// TestPhase2OpenPRCleanMergeCollisionOracle creates a two-branch synthetic TS trap repo:
//   - main:    exports `charge(amount: number)` + `checkout.ts` calling `charge(100)`
//   - pr-other (open PR): adds a new caller `billing.ts` calling `charge(50)`
//   - pr-head  (current PR): changes `charge(amount: number, currency: string)` and updates `checkout.ts`
// Both branches merge with ZERO git text conflicts, but `tsc --noEmit` fails on the merged tree!
// Expected: openpr stamps GradeProven without any LLM keys.
func TestPhase2OpenPRCleanMergeCollisionOracle(t *testing.T) {
	ctx := context.Background()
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

	write("tsconfig.json", `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "NodeNext",
    "moduleResolution": "NodeNext",
    "strict": true,
    "noEmit": true
  },
  "include": ["src/**/*.ts"]
}`)
	write("src/payments.ts", `export function charge(amount: number): string {
  return "charged:" + amount;
}
`)
	write("src/checkout.ts", `import { charge } from "./payments.js";
export function runCheckout(): string {
  return charge(100);
}
`)
	run("add", ".")
	run("commit", "-m", "base main")

	// Branch 1 (other open PR): adds a new caller of charge(50) in a separate file (zero text conflict).
	run("checkout", "-b", "pr-42-invoice-caller")
	write("src/invoice.ts", `import { charge } from "./payments.js";
export function payInvoice(): string {
  return charge(50);
}
`)
	run("add", ".")
	run("commit", "-m", "pr-42: add invoice caller")

	// Branch 2 (current PR under review): adds required currency arg and updates checkout.ts.
	run("checkout", "main")
	run("checkout", "-b", "pr-43-add-currency")
	write("src/payments.ts", `export function charge(amount: number, currency: string): string {
  return currency + ":" + amount;
}
`)
	write("src/checkout.ts", `import { charge } from "./payments.js";
export function runCheckout(): string {
  return charge(100, "USD");
}
`)
	run("add", ".")
	run("commit", "-m", "pr-43: require currency argument")

	cfg := config.Default()
	cfg.Analyzers.Invariants.Enabled = false
	cfg.Analyzers.Mutation.Enabled = false
	cfg.Analyzers.DiffFuzz.Enabled = false
	cfg.Analyzers.LLMReview.Enabled = false
	cfg.Analyzers.OpenPR.Enabled = true

	report, _, err := engine.Run(ctx, engine.Options{
		RepoRoot:  repo,
		BaseRef:   "main",
		HeadRef:   "HEAD",
		Config:    &cfg,
		Analyzers: []analyzer.Analyzer{openpr.New()},
	})
	if err != nil {
		t.Fatalf("engine.Run error: %v", err)
	}

	if len(report.Findings) != 1 {
		t.Fatalf("expected 1 PROVEN openpr collision finding, got %d: %+v", len(report.Findings), report.Findings)
	}
	f := report.Findings[0]
	if f.Grade != core.GradeProven {
		t.Fatalf("expected GradeProven, got %s", f.Grade.String())
	}
	if f.Analyzer != "openpr" {
		t.Fatalf("expected analyzer openpr, got %q", f.Analyzer)
	}
	if !strings.Contains(f.Title, "pr-42-invoice-caller") {
		t.Fatalf("expected colliding branch name in title, got %q", f.Title)
	}
	if !strings.Contains(f.Proof, "TS2554") {
		t.Fatalf("expected TS2554 argument-count error in proof, got %q", f.Proof)
	}
	// Verify real working directory was NOT mutated (src/invoice.ts must not exist on pr-43).
	if _, err := os.Stat(filepath.Join(repo, "src", "invoice.ts")); !os.IsNotExist(err) {
		t.Fatalf("real working directory was mutated: src/invoice.ts leaked from worktree")
	}
}
