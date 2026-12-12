package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/publisher"
	"github.com/vatsalpatel/litmus/internal/trace"
)

const version = "0.1.0-dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "check":
		runCheck(os.Args[2:])
	case "review":
		fmt.Fprintln(os.Stderr, "litmus review (GitHub PR mode): planned for Phase 2 — see SPEC.md")
		os.Exit(2)
	case "eval":
		fmt.Fprintln(os.Stderr, "litmus eval (offline benchmark suite): planned for Phase 4 — see SPEC.md")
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

func runCheck(args []string) {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	repo := fs.String("repo", ".", "Path to git repository")
	base := fs.String("base", "main", "Base git ref to diff against")
	head := fs.String("head", "HEAD", "Head git ref to review")
	_ = fs.Parse(args)

	cfg := config.Default()
	rec := trace.NewRecorder()
	start := time.Now()
	rec.Record("setup", "cli", "initialized local check", 0, map[string]any{
		"repo": *repo,
		"base": *base,
		"head": *head,
	})

	// Phase 1 starter scaffold: wire diff parser, plugins/lang-ts, invariants, and Skeptic here.
	report := &core.ReviewReport{
		RepoRoot: *repo,
		BaseRef:  *base,
		HeadRef:  *head,
		Stats: core.ReviewStats{
			Duration: time.Since(start),
		},
	}

	pub := publisher.NewTerminalPublisher(os.Stdout)
	if err := pub.Publish(context.Background(), report); err != nil {
		fmt.Fprintf(os.Stderr, "publish error: %v\n", err)
		os.Exit(1)
	}
	_ = cfg
}

func printUsage() {
	fmt.Print(`Litmus — Evidence-first, proof-carrying AI PR review harness

Usage:
  litmus check  [--repo PATH] [--base REF] [--head REF]   Run local review on a branch diff
  litmus review --pr NUMBER                               Review a GitHub PR (Phase 2)
  litmus eval   [--suite PATH]                            Run offline eval benchmark (Phase 4)
  litmus version                                          Print version
`)
}
