package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/vatsalpatel/litmus/internal/eval"
	"github.com/vatsalpatel/litmus/internal/review"
)

func runEval(args []string) {
	os.Exit(evalMain(args, os.Stdout, os.Stderr))
}

// evalMain implements `litmus eval` and returns the process exit code.
func evalMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	suite := fs.String("suite", "evals", "Directory of eval cases (or a single case directory)")
	cases := fs.String("cases", "", "Comma-separated case names to run (default: all)")
	kind := fs.String("kind", "all", "Which cases to run: synthetic, replay or all")
	out := fs.String("out", ".litmus/eval", "Output directory for scorecard.json, scorecard.md and per-case traces")
	cache := fs.String("cache", "", "Cache of replay source clones and tools (default <user cache dir>/litmus/eval)")
	offline := fs.Bool("offline", false, "Never fetch replay sources or tools; uncached replay cases are skipped")
	noLLM := fs.Bool("no-llm", false, "Run deterministic analyzers only (reproducible scorecard)")
	tolerance := fs.Int("tolerance", eval.DefaultTolerance, "Line slack when matching a finding to an expected location")
	caseTimeout := fs.Duration("case-timeout", 10*time.Minute, "Timeout for one case")
	baseline := fs.Bool("baseline", false, "Score a plain-LLM reviewer (one call, same model and diff, no Litmus analyzers/Skeptic) instead of Litmus")
	cfgPath := fs.String("config", "", "Config file applied to every case (default: each case's own .litmus.yaml, else built-in defaults)")
	parallel := fs.Int("parallel", min(4, runtime.NumCPU()), "Cases to run at once (replay cases still take turns)")
	strict := fs.Bool("strict", false, "Exit 1 unless every synthetic bug is caught, every clean synthetic PR gets no comment, and no case errors")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sc, err := eval.Run(ctx, eval.Options{
		Suite: *suite, Cases: splitList(*cases), Kind: *kind, OutDir: *out, CacheDir: *cache,
		Offline: *offline, NoLLM: *noLLM, Baseline: *baseline, Tolerance: *tolerance, CaseTimeout: *caseTimeout, Parallel: *parallel,
		Version: version, Log: stderr,
		ReviewTemplate: review.Options{ConfigPath: *cfgPath},
	})
	if err != nil {
		fmt.Fprintf(stderr, "litmus eval: %v\n", err)
		return 1
	}
	jsonPath, mdPath, err := sc.WriteFiles(*out)
	if err != nil {
		fmt.Fprintf(stderr, "litmus eval: %v\n", err)
		return 1
	}
	if err := sc.WriteMarkdown(stdout); err != nil {
		fmt.Fprintf(stderr, "litmus eval: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "\nScorecard: %s\n           %s\n", jsonPath, mdPath)
	if *strict {
		m := sc.Summary["synthetic"]
		noisy := m.CleanCases - m.CleanSilent
		if m.Missed > 0 || noisy > 0 || sc.Summary["all"].Errors > 0 {
			fmt.Fprintf(stderr, "litmus eval: --strict: %d synthetic miss(es), %d clean synthetic PR(s) with comments, %d error(s)\n",
				m.Missed, noisy, sc.Summary["all"].Errors)
			return 1
		}
	}
	return 0
}
