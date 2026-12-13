package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/github"
	"github.com/vatsalpatel/litmus/internal/publisher"
	"github.com/vatsalpatel/litmus/internal/review"
)

// runReview reviews a GitHub pull request and posts the result as a review.
func runReview(args []string) {
	fs := flag.NewFlagSet("review", flag.ExitOnError)
	repo := fs.String("repo", ".", "Path to the local clone (or a subdirectory of it) with full history")
	prNum := fs.Int("pr", 0, "Pull request number (default: from $GITHUB_EVENT_PATH)")
	slug := fs.String("github-repo", "", "owner/name (default $GITHUB_REPOSITORY)")
	remote := fs.String("remote", "origin", "Git remote to fetch PR heads from")
	dryRun := fs.Bool("dry-run", false, "Print the review JSON instead of posting it")
	cfgPath := fs.String("config", "", "Config file (default <repo>/.litmus.yaml)")
	tracePath := fs.String("trace", "", "Trace output path (default review.trace_path inside --repo)")
	noLLM := fs.Bool("no-llm", false, "Skip the LLM Skeptic; OBSERVED findings are reported unverified")
	timeout := fs.Duration("timeout", 15*time.Minute, "Overall run timeout")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	fail := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "litmus review: "+format+"\n", a...)
		os.Exit(1)
	}

	number := *prNum
	if number == 0 {
		n, err := prFromEvent(os.Getenv("GITHUB_EVENT_PATH"))
		if err != nil {
			fail("%v (pass --pr)", err)
		}
		number = n
	}
	client, err := github.NewFromEnv(os.Getenv, *slug)
	if err != nil && !(errors.Is(err, github.ErrNoToken) && *dryRun) {
		fail("%v", err)
	}
	pr, err := client.GetPR(ctx, number)
	if err != nil {
		fail("%v", err)
	}
	if pr.State != "" && pr.State != "open" {
		fmt.Fprintf(os.Stderr, "litmus review: #%d is %s; nothing to review\n", number, pr.State)
		return
	}

	dir, err := filepath.Abs(*repo)
	if err != nil {
		fail("%v", err)
	}
	if err := ensureCommit(ctx, dir, *remote, pr.Head.SHA, fmt.Sprintf("refs/pull/%d/head", number)); err != nil {
		fail("%v", err)
	}
	if err := ensureCommit(ctx, dir, *remote, pr.Base.SHA, "refs/heads/"+pr.Base.Ref); err != nil {
		fail("%v", err)
	}
	subdir, err := repoSubdir(ctx, dir)
	if err != nil {
		fail("%v", err)
	}

	res, err := review.Run(ctx, review.Options{
		RepoDir:    dir,
		Base:       pr.Base.SHA,
		Head:       pr.Head.SHA,
		MergeBase:  true,
		ConfigPath: *cfgPath,
		TracePath:  *tracePath,
		NoLLM:      *noLLM,
		OpenPRs: &github.OpenPRSource{Client: client, Self: number, Base: pr.Base.Ref, RepoDir: dir,
			Remote: *remote, Subdir: subdir},
		Log: os.Stderr,
	})
	if err != nil {
		if res != nil {
			fmt.Fprintf(os.Stderr, "trace: %s\n", res.TracePath)
		}
		fail("%v", err)
	}
	// Human-readable copy for the CI log.
	_ = publisher.NewTerminalPublisher(os.Stderr).Publish(ctx, res.Report)

	gh := &publisher.GitHubPublisher{
		Client: client, PR: number, CommitSHA: pr.Head.SHA, Diffs: res.Diffs,
		PathPrefix: subdir, Log: os.Stderr,
	}
	if *dryRun {
		gh.DryRun = os.Stdout
	}
	if err := gh.Publish(ctx, res.Report); err != nil {
		fail("%v", err)
	}
	fmt.Fprintf(os.Stderr, "\nTrace: %s\n", res.TracePath)
}

// prFromEvent reads the PR number from a GitHub Actions event payload.
func prFromEvent(path string) (int, error) {
	if path == "" {
		return 0, errors.New("no PR number: $GITHUB_EVENT_PATH is not set")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read event: %w", err)
	}
	var ev struct {
		Number      int `json:"number"`
		PullRequest struct {
			Number int `json:"number"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return 0, fmt.Errorf("parse event: %w", err)
	}
	if ev.PullRequest.Number > 0 {
		return ev.PullRequest.Number, nil
	}
	if ev.Number > 0 {
		return ev.Number, nil
	}
	return 0, errors.New("event payload has no pull request number")
}

// ensureCommit fetches ref when sha is missing locally (e.g. shallow CI clones).
func ensureCommit(ctx context.Context, dir, remote, sha, ref string) error {
	if git.HasCommit(ctx, dir, sha) {
		return nil
	}
	if err := git.FetchRef(ctx, dir, remote, ref); err != nil {
		return fmt.Errorf("fetch %s: %w", ref, err)
	}
	if !git.HasCommit(ctx, dir, sha) {
		return fmt.Errorf("commit %s (%s) not available locally; check out with fetch-depth: 0", sha, ref)
	}
	return nil
}

// repoSubdir returns dir relative to its git work-tree root ("" at the root).
func repoSubdir(ctx context.Context, dir string) (string, error) {
	top, err := git.TopLevel(ctx, dir)
	if err != nil {
		return "", err
	}
	realTop, err1 := filepath.EvalSymlinks(top)
	realDir, err2 := filepath.EvalSymlinks(dir)
	if err := errors.Join(err1, err2); err != nil {
		return "", err
	}
	rel, err := filepath.Rel(realTop, realDir)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("%s is not inside %s", dir, top)
	}
	if rel == "." {
		return "", nil
	}
	return filepath.ToSlash(rel), nil
}
