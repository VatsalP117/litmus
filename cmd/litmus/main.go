package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/analyzer/difffuzz"
	"github.com/vatsalpatel/litmus/internal/analyzer/invariants"
	"github.com/vatsalpatel/litmus/internal/analyzer/llmreview"
	"github.com/vatsalpatel/litmus/internal/analyzer/mutation"
	"github.com/vatsalpatel/litmus/internal/analyzer/openpr"
	"github.com/vatsalpatel/litmus/internal/engine"
	"github.com/vatsalpatel/litmus/internal/eval"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/publisher"
	"github.com/vatsalpatel/litmus/internal/trace"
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
		runReview(os.Args[2:])
	case "eval":
		runEval(os.Args[2:])
	case "trace":
		runTrace(os.Args[2:])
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
		openpr.New(),
		mutation.New(),
		difffuzz.New(),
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

func runReview(args []string) {
	fs := flag.NewFlagSet("review", flag.ExitOnError)
	repo := fs.String("repo", ".", "Path to git repository")
	prNum := fs.Int("pr", 0, "GitHub Pull Request number")
	owner := fs.String("owner", "", "GitHub repository owner")
	repoName := fs.String("repo-name", "", "GitHub repository name")
	base := fs.String("base", "main", "Base git ref")
	head := fs.String("head", "HEAD", "Head git ref")
	dryRun := fs.Bool("dry-run", false, "Print GitHub review JSON payload instead of posting")
	_ = fs.Parse(args)

	ctx := context.Background()
	diffs, err := git.DiffRefs(ctx, *repo, *base, *head)
	if err != nil {
		fmt.Fprintf(os.Stderr, "litmus review diff error: %v\n", err)
		os.Exit(1)
	}
	report, _, err := engine.Run(ctx, engine.Options{
		RepoRoot:   *repo,
		BaseRef:    *base,
		HeadRef:    *head,
		Analyzers:  defaultAnalyzers(),
		WriteTrace: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "litmus review error: %v\n", err)
		os.Exit(1)
	}

	commitSHA, _ := git.ResolveRef(ctx, *repo, *head)
	pub := &publisher.GitHubPublisher{
		Owner:     *owner,
		Repo:      *repoName,
		PRNumber:  *prNum,
		CommitSHA: commitSHA,
		Token:     os.Getenv("GITHUB_TOKEN"),
		Diffs:     diffs,
		DryRun:    *dryRun || os.Getenv("GITHUB_TOKEN") == "",
		DryRunOut: os.Stdout,
	}
	if err := pub.Publish(ctx, report); err != nil {
		fmt.Fprintf(os.Stderr, "litmus review publish error: %v\n", err)
		os.Exit(1)
	}
}

func runEval(args []string) {
	fs := flag.NewFlagSet("eval", flag.ExitOnError)
	suitePath := fs.String("suite", "evals/suite.json", "Path to evaluation suite manifest")
	outJSON := fs.String("out-json", "", "Write reproducible JSON scorecard to file")
	outMD := fs.String("out-md", "", "Write Markdown scorecard to file")
	jsonOnly := fs.Bool("json", false, "Print JSON scorecard to stdout instead of Markdown")
	_ = fs.Parse(args)

	sc, err := eval.RunSuite(context.Background(), *suitePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "litmus eval error: %v\n", err)
		os.Exit(1)
	}

	jsonBytes, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "litmus eval marshal error: %v\n", err)
		os.Exit(1)
	}
	md := eval.RenderMarkdown(sc)

	if *outJSON != "" {
		if err := os.MkdirAll(filepath.Dir(*outJSON), 0o755); err == nil {
			if err := os.WriteFile(*outJSON, append(jsonBytes, '\n'), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "write json scorecard: %v\n", err)
				os.Exit(1)
			}
		}
	}
	if *outMD != "" {
		if err := os.MkdirAll(filepath.Dir(*outMD), 0o755); err == nil {
			if err := os.WriteFile(*outMD, []byte(md), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "write markdown scorecard: %v\n", err)
				os.Exit(1)
			}
		}
	}

	if *jsonOnly {
		os.Stdout.Write(append(jsonBytes, '\n'))
	} else {
		fmt.Print(md)
	}
	if sc.TrapsPassed != sc.TrapsTotal {
		os.Exit(1)
	}
}

func runTrace(args []string) {
	fs := flag.NewFlagSet("trace", flag.ExitOnError)
	path := fs.String("path", ".litmus/trace.json", "Path to Litmus flight-recorder trace.json")
	_ = fs.Parse(args)

	raw, err := os.ReadFile(*path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "litmus trace read error: %v\n", err)
		os.Exit(1)
	}
	var rec trace.Recorder
	if err := json.Unmarshal(raw, &rec); err != nil {
		fmt.Fprintf(os.Stderr, "litmus trace parse error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Litmus Trace (%s) — %d events\n", rec.StartedAt.Format("2006-01-02T15:04:05Z"), len(rec.Events))
	for _, ev := range rec.Events {
		fmt.Printf("  [%-8s] %-12s %s", ev.Stage, ev.Component, ev.Message)
		if ev.Duration > 0 {
			fmt.Printf(" (%s)", ev.Duration)
		}
		if reason, ok := ev.Meta["reason"].(string); ok && reason != "" {
			fmt.Printf(" — %s", reason)
		}
		fmt.Println()
	}
}

func printUsage() {
	fmt.Print(`Litmus — Evidence-first, proof-carrying AI PR review harness

Usage:
  litmus check  [--repo PATH] [--base REF] [--head REF] [--json]   Run local review on a branch diff
  litmus review --pr NUMBER [--repo PATH] [--base REF] [--dry-run] Review a GitHub PR
  litmus eval   [--suite PATH] [--out-json FILE] [--out-md FILE]   Run offline eval benchmark suite
  litmus trace  [--path FILE]                                      Inspect .litmus/trace.json
  litmus version                                                   Print version
`)
}
