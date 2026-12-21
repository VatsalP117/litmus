package lang

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestStdioAdapterSymbolsAndMutate(t *testing.T) {
	pluginDir, err := DiscoverLangTSDir("")
	if err != nil {
		t.Fatalf("DiscoverLangTSDir: %v", err)
	}

	ctx := context.Background()
	adapter, err := NewStdioAdapter(ctx, StdioOptions{PluginDir: pluginDir})
	if err != nil {
		t.Fatalf("NewStdioAdapter: %v", err)
	}
	defer adapter.Close()

	if adapter.Name() != "typescript" {
		t.Fatalf("expected adapter name typescript, got %q", adapter.Name())
	}
	if !slices.Contains(adapter.Capabilities(), CapSymbols) || !slices.Contains(adapter.Capabilities(), CapMutate) {
		t.Fatalf("missing expected capabilities: %v", adapter.Capabilities())
	}

	// Verify symbols extraction on evals/traps/missing-auth
	trapDir, err := filepath.Abs(filepath.Join("..", "..", "evals", "traps", "missing-auth"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := adapter.Symbols(ctx, SymbolsRequest{
		RepoRoot:     trapDir,
		ChangedFiles: []string{"src/routes/refund.ts", "src/routes/health.ts"},
		SiblingFiles: []string{"src/routes/charge.ts", "src/routes/cancel.ts"},
	})
	if err != nil {
		t.Fatalf("Symbols() error: %v", err)
	}
	if len(resp.Symbols) < 4 {
		t.Fatalf("expected at least 4 symbols, got %d: %+v", len(resp.Symbols), resp.Symbols)
	}

	byFile := make(map[string]SymbolInfo)
	for _, s := range resp.Symbols {
		byFile[s.File] = s
	}
	if !slices.Contains(byFile["src/routes/charge.ts"].Guards, "requireAuth") {
		t.Fatalf("expected requireAuth guard in charge.ts, got %+v", byFile["src/routes/charge.ts"])
	}
	if slices.Contains(byFile["src/routes/refund.ts"].Guards, "requireAuth") {
		t.Fatalf("did not expect requireAuth guard in refund.ts, got %+v", byFile["src/routes/refund.ts"])
	}

	// Verify AST mutant generation on a temp TS file
	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "discount.ts")
	src := `export function applyDiscount(price: number, isVip: boolean): number {
  if (price <= 0) {
    return 0;
  }
  if (isVip && price > 100) {
    return price * 0.8;
  }
  return price;
}
`
	if err := os.WriteFile(srcFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	mutants, err := adapter.Mutate(ctx, MutateRequest{
		File:         srcFile,
		ChangedLines: []int{2, 5},
		MaxMutants:   10,
	})
	if err != nil {
		t.Fatalf("Mutate() error: %v", err)
	}
	if len(mutants) < 2 {
		t.Fatalf("expected >= 2 mutants on changed lines 2 & 5, got %d: %+v", len(mutants), mutants)
	}
	for _, m := range mutants {
		if m.Line != 2 && m.Line != 5 {
			t.Fatalf("mutant leaked outside changed lines: line=%d (%+v)", m.Line, m)
		}
		if m.PatchedSrc == "" || m.PatchedSrc == src {
			t.Fatalf("expected valid modified patched_src for mutant %+v", m)
		}
	}
}
