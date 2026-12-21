package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/invariants"
	"github.com/vatsalpatel/litmus/internal/analyzer/llmreview"
	"github.com/vatsalpatel/litmus/internal/engine"
	"github.com/vatsalpatel/litmus/internal/publisher"
)

const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "check":
		runCheck(os.Args[2:])
	case "review":
		fmt.Fprintln(os.Stderr, "litmus review (GitHub PR mode): wiring in Phase 2")
		os.Exit(2)
	case "eval":
		fmt.Fprintln(os.Stderr, "litmus eval (offline benchmark suite): wiring in Phase 4")
		os.Exit(2)
	case "version", "--version", "-v":
		fmt.Printf("litmus %s\n", version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func defaultAnalyzers() []analyzer.Analyzer {
	return []analyzer.Analyzer{
		invariants.New(),
		llmreview.New(),
	}
}

func runCheck(args []string) {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	repo := fs.String("repo", ".", "Path to git repository or target project directory")
	base := fs.String("base", "main", "Base git ref to diff against")
	head := fs.String("head", "HEAD", "Head git ref to review")
	tracePath := fs.String("trace", "", "Override path for .litmus/trace.json")
	jsonOut := fs.Bool("json", false, "Output ReviewReport as JSON")
	_ = fs.Parse(args)

	ctx := context.Background()
	report, _, err := engine.Run(ctx, engine.Options{
		RepoRoot:   *repo,
		BaseRef:    *base,
		HeadRef:    *head,
		Analyzers:  defaultAnalyzers(),
		WriteTrace: true,
		TracePath:  *tracePath,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "litmus check error: %v\n", err)
		os.Exit(1)
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
		return
	}

	pub := publisher.NewTerminalPublisher(os.Stdout)
	if err := pub.Publish(ctx, report); err != nil {
		fmt.Fprintf(os.Stderr, "publish error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`Litmus — Evidence-first, proof-carrying AI PR review harness

Usage:
  litmus check  [--repo PATH] [--base REF] [--head REF] [--json]   Run local review on a branch diff
  litmus review --pr NUMBER [--repo PATH] [--base REF]             Review a GitHub PR
  litmus eval   [--suite PATH] [--out-json FILE] [--out-md FILE]   Run offline eval benchmark
  litmus version                                                   Print version
`)
}
