package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/vatsalpatel/litmus/internal/publisher"
	"github.com/vatsalpatel/litmus/internal/review"
)

const version = "0.5.0-dev"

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
	case "fix":
		runFix(os.Args[2:])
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
	repo := fs.String("repo", ".", "Path to the repository (or a subdirectory of one)")
	base := fs.String("base", "main", "Base git ref to diff against")
	head := fs.String("head", "HEAD", "Head git ref to review")
	files := fs.String("files", "", "Comma-separated repo-relative files to review as newly added (skips git diff)")
	openPRs := fs.String("open-prs", "", "Comma-separated local refs to treat as other open PRs (openpr collision check)")
	mergeBase := fs.Bool("merge-base", false, "Diff --head against merge-base(--base, --head), as GitHub does for PRs")
	cfgPath := fs.String("config", "", "Config file (default <repo>/.litmus.yaml)")
	tracePath := fs.String("trace", "", "Trace output path (default review.trace_path inside --repo)")
	noLLM := fs.Bool("no-llm", false, "Skip the LLM Skeptic; OBSERVED findings are reported unverified")
	timeout := fs.Duration("timeout", 10*time.Minute, "Overall run timeout")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	res, err := review.Run(ctx, review.Options{
		RepoDir:    *repo,
		Base:       *base,
		Head:       *head,
		Files:      splitList(*files),
		OpenPRRefs: splitList(*openPRs),
		MergeBase:  *mergeBase,
		ConfigPath: *cfgPath,
		TracePath:  *tracePath,
		NoLLM:      *noLLM,
		Log:        os.Stderr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "litmus check: %v\n", err)
		if res != nil {
			fmt.Fprintf(os.Stderr, "trace: %s\n", res.TracePath)
		}
		os.Exit(1)
	}

	pub := publisher.NewTerminalPublisher(os.Stdout)
	if err := pub.Publish(ctx, res.Report); err != nil {
		fmt.Fprintf(os.Stderr, "publish error: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stdout, "\nTrace: %s\n", res.TracePath)
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func printUsage() {
	fmt.Print(`Litmus — Evidence-first, proof-carrying AI PR review harness

Usage:
  litmus check  [--repo PATH] [--base REF] [--head REF]   Run local review on a branch diff
                [--files a.ts,b.ts] [--open-prs ref1,ref2] [--merge-base]
                [--no-llm] [--config FILE] [--trace FILE]
  litmus review [--pr NUMBER] [--dry-run] [--repo PATH]   Review a GitHub PR and post inline comments
                [--github-repo owner/name] [--no-llm]
  litmus fix    [--event FILE | --pr N --finding ID]     Answer an "@litmus fix" comment with a
                [--push] [--dry-run] [--no-llm]           verified patch (reply, or commit with --push)
  litmus eval   [--suite DIR] [--cases a,b] [--kind K]     Score Litmus on the trap suite and replayed
                [--no-llm] [--offline] [--out DIR] [--strict] real PRs; writes a JSON + Markdown scorecard
  litmus version                                          Print version

LLM credentials are read from the environment (ANTHROPIC_API_KEY, or
OPENAI_API_KEY for openai_compat; override with llm.api_key_env). Without a key
the Skeptic is skipped and OBSERVED findings are reported unverified.
litmus review and litmus fix read GITHUB_TOKEN, GITHUB_REPOSITORY, GITHUB_API_URL and
GITHUB_EVENT_PATH (as set by GitHub Actions); the token never reaches
target-repo subprocesses.
The TypeScript adapter is found at plugins/lang-ts/dist/index.js (or $LITMUS_LANG_TS).
`)
}
