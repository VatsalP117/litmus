package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/vatsalpatel/litmus/internal/config"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/fixer"
	"github.com/vatsalpatel/litmus/internal/github"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/publisher"
	"github.com/vatsalpatel/litmus/internal/review"
	"github.com/vatsalpatel/litmus/internal/sandbox"
)

func runFix(args []string) {
	os.Exit(fixMain(args, os.Stdout, os.Stderr, os.Getenv))
}

// fixRequest is an `@litmus fix` comment, from a GitHub event or flags.
type fixRequest struct {
	PR          int
	CommentID   int64
	Kind        github.CommentKind
	InReplyTo   int64
	Body        string
	Author      string
	AuthorType  string
	Association string
}

// fixCommand matches "@litmus fix" at the start of a line, with an optional
// finding fingerprint.
var fixCommand = regexp.MustCompile(`(?mi)^\s*@litmus\s+fix\b[ \t]*([0-9a-f]{16})?`)

// trustedAssociations may trigger fixes: they can already push to the repo.
var trustedAssociations = map[string]bool{"OWNER": true, "MEMBER": true, "COLLABORATOR": true}

func fixMain(args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("fix", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "Path to the local clone (or a subdirectory of it) with full history")
	eventPath := fs.String("event", getenv("GITHUB_EVENT_PATH"), "GitHub event payload (issue_comment or pull_request_review_comment)")
	prNum := fs.Int("pr", 0, "Pull request number (manual runs, instead of --event)")
	findingFP := fs.String("finding", "", "Finding fingerprint to fix (manual runs; from the <!-- litmus:finding ... --> marker)")
	slug := fs.String("github-repo", "", "owner/name (default $GITHUB_REPOSITORY)")
	remote := fs.String("remote", "origin", "Git remote to fetch PR heads from and push fixes to")
	push := fs.Bool("push", false, "Push a verified fix as a commit on the PR branch (same-repository PRs only)")
	allowForks := fs.Bool("allow-forks", false, "Also fix PRs from forks (runs their code with this workflow's privileges; push is never allowed)")
	dryRun := fs.Bool("dry-run", false, "Print the reply instead of posting it; never pushes")
	cfgPath := fs.String("config", "", "Config file (default <repo>/.litmus.yaml)")
	noLLM := fs.Bool("no-llm", false, "Only apply patches the finding already carries; never ask the LLM")
	timeout := fs.Duration("timeout", 20*time.Minute, "Overall run timeout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	logf := func(format string, a ...any) { fmt.Fprintf(stderr, "litmus fix: "+format+"\n", a...) }

	// 1. What was asked, and by whom.
	var req fixRequest
	if *prNum > 0 {
		req = fixRequest{PR: *prNum, Body: "@litmus fix " + *findingFP, Association: "OWNER"}
	} else {
		r, err := readFixEvent(*eventPath)
		if err != nil {
			logf("%v (pass --pr and --finding for a manual run)", err)
			return 1
		}
		if r == nil {
			logf("event is not a new comment; nothing to do")
			return 0
		}
		req = *r
	}
	m := fixCommand.FindStringSubmatch(req.Body)
	if m == nil {
		logf("comment does not ask for `@litmus fix`; nothing to do")
		return 0
	}
	if strings.EqualFold(req.AuthorType, "Bot") || strings.Contains(req.Body, "<!-- litmus:") {
		logf("ignoring a comment written by a bot")
		return 0
	}
	client, err := github.NewFromEnv(getenv, *slug)
	if err != nil && !(errors.Is(err, github.ErrNoToken) && *dryRun) {
		logf("%v", err)
		return 1
	}
	reply := func(body string) int {
		body += fmt.Sprintf("\n\n<!-- litmus:fix-reply %d -->", req.CommentID)
		if *dryRun || client == nil || client.Token == "" {
			fmt.Fprintln(stdout, body)
			return 0
		}
		if req.Kind == github.KindReview && req.CommentID > 0 {
			err = client.ReplyToReviewComment(ctx, req.PR, req.CommentID, body)
		} else {
			err = client.CreateIssueComment(ctx, req.PR, body)
		}
		if err != nil {
			logf("post reply: %v", err)
			return 1
		}
		return 0
	}
	if !trustedAssociations[req.Association] {
		logf("%s (%s) may not trigger fixes", req.Author, req.Association)
		return reply(fmt.Sprintf("@%s only repository owners, members and collaborators can ask Litmus for fixes.", req.Author))
	}
	if !*dryRun && req.CommentID > 0 {
		_ = client.AddReaction(ctx, req.Kind, req.CommentID, "eyes") // best effort acknowledgement
	}

	// 2. Which finding.
	fp := m[1]
	if fp == "" && req.InReplyTo > 0 && client != nil && client.Token != "" {
		parent, err := client.GetReviewComment(ctx, req.InReplyTo)
		if err != nil {
			logf("read parent comment: %v", err)
			return 1
		}
		if fps := publisher.FingerprintsIn(parent.Body); len(fps) > 0 {
			fp = fps[0]
		}
	}

	// 3. The PR, checked out and re-reviewed at its head.
	pr, err := client.GetPR(ctx, req.PR)
	if err != nil {
		logf("%v", err)
		return 1
	}
	if pr.State != "" && pr.State != "open" {
		return reply(fmt.Sprintf("#%d is %s; nothing to fix.", req.PR, pr.State))
	}
	fork := pr.Head.Repo == nil || pr.Base.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, pr.Base.Repo.FullName)
	if fork && !*allowForks {
		return reply("Litmus does not run fixes for pull requests from forks: that would execute their code with this workflow's privileges.")
	}
	dir, err := filepath.Abs(*repo)
	if err != nil {
		logf("%v", err)
		return 1
	}
	if err := ensureCommit(ctx, dir, *remote, pr.Head.SHA, fmt.Sprintf("refs/pull/%d/head", req.PR)); err != nil {
		logf("%v", err)
		return 1
	}
	if err := ensureCommit(ctx, dir, *remote, pr.Base.SHA, "refs/heads/"+pr.Base.Ref); err != nil {
		logf("%v", err)
		return 1
	}
	subdir, err := repoSubdir(ctx, dir)
	if err != nil {
		logf("%v", err)
		return 1
	}
	openPRs := &github.OpenPRSource{Client: client, Self: req.PR, Base: pr.Base.Ref, RepoDir: dir, Remote: *remote, Subdir: subdir}
	res, err := review.Run(ctx, review.Options{
		RepoDir: dir, Base: pr.Base.SHA, Head: pr.Head.SHA, MergeBase: true, ConfigPath: *cfgPath,
		TracePath: filepath.Join(os.TempDir(), fmt.Sprintf("litmus-fix-review-%d.json", req.PR)),
		NoLLM:     *noLLM, OpenPRs: openPRs, Log: stderr, Getenv: getenv,
	})
	if err != nil {
		logf("review: %v", err)
		return 1
	}
	if fp == "" {
		return reply(listFindings(res.Report.Findings))
	}
	var target *core.Finding
	for i, f := range res.Raw {
		if publisher.Fingerprint(f) == fp {
			target = &res.Raw[i]
			break
		}
	}
	if target == nil {
		return reply(fmt.Sprintf("Litmus no longer reproduces finding `%s` on %s: it may already be fixed. Nothing to do.", fp, short(pr.Head.SHA)))
	}

	// 4. Propose and verify.
	var provider llm.Provider
	if !*noLLM {
		cfg, _, cerr := loadConfig(dir, *cfgPath)
		if cerr == nil {
			if p, perr := llm.FromConfig(cfg.LLM, getenv); perr == nil {
				provider = p
			}
		}
	}
	out, err := fixer.Fix(ctx, fixer.Options{
		RepoDir: dir, Base: pr.Base.SHA, Head: pr.Head.SHA, Finding: *target, ConfigPath: *cfgPath,
		Provider: provider, OpenPRs: openPRs, Log: stderr,
	})
	if errors.Is(err, fixer.ErrNoCandidate) {
		return reply(fmt.Sprintf("**Litmus fix** · %s\n\nThis finding carries no patch, and no LLM is configured to draft one. Add an `ANTHROPIC_API_KEY` secret (or configure `llm` in `.litmus.yaml`) to let Litmus propose a verified patch.", target.Title))
	}
	if err != nil {
		logf("fix: %v", err)
		return 1
	}

	// 5. Push (optional) and answer.
	pushed := ""
	if out.Fixed && *push && !*dryRun {
		switch {
		case fork:
			logf("not pushing to a fork")
		default:
			if perr := pushCommit(ctx, dir, *remote, out.Winner.Commit, pr.Head.Ref, client.Token); perr != nil {
				logf("push: %v", perr)
				pushed = "failed: " + perr.Error()
			} else {
				pushed = out.Winner.Commit
			}
		}
	}
	return reply(FixReply(*target, fp, out, pushed))
}

func loadConfig(dir, path string) (config.Config, string, error) {
	if path != "" {
		c, err := config.Load(path)
		return c, path, err
	}
	return config.LoadForRepo(dir)
}

// readFixEvent parses a comment event; nil means "not a new comment".
func readFixEvent(path string) (*fixRequest, error) {
	if path == "" {
		return nil, errors.New("no event: $GITHUB_EVENT_PATH is not set")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read event: %w", err)
	}
	var ev struct {
		Action string `json:"action"`
		Issue  *struct {
			Number      int             `json:"number"`
			PullRequest json.RawMessage `json:"pull_request"`
		} `json:"issue"`
		PullRequest *struct {
			Number int `json:"number"`
		} `json:"pull_request"`
		Comment *struct {
			ID                int64        `json:"id"`
			Body              string       `json:"body"`
			InReplyToID       int64        `json:"in_reply_to_id"`
			AuthorAssociation string       `json:"author_association"`
			User              *github.User `json:"user"`
		} `json:"comment"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, fmt.Errorf("parse event: %w", err)
	}
	if ev.Comment == nil || (ev.Action != "" && ev.Action != "created") {
		return nil, nil
	}
	r := &fixRequest{CommentID: ev.Comment.ID, Body: ev.Comment.Body, InReplyTo: ev.Comment.InReplyToID,
		Association: ev.Comment.AuthorAssociation}
	if ev.Comment.User != nil {
		r.Author, r.AuthorType = ev.Comment.User.Login, ev.Comment.User.Type
	}
	switch {
	case ev.PullRequest != nil && ev.PullRequest.Number > 0:
		r.PR, r.Kind = ev.PullRequest.Number, github.KindReview
	case ev.Issue != nil && len(ev.Issue.PullRequest) > 0 && string(ev.Issue.PullRequest) != "null":
		r.PR, r.Kind = ev.Issue.Number, github.KindIssue
	default:
		return nil, nil // a comment on a plain issue
	}
	return r, nil
}

// FixReply renders the answer to an `@litmus fix` comment.
func FixReply(f core.Finding, fp string, res *fixer.Result, pushed string) string {
	var b strings.Builder
	if res.Fixed {
		w := res.Winner
		fmt.Fprintf(&b, "**Litmus fix · verified** — %s (`%s`)\n\n%s.\n\n", f.Title, fp, capitalize(w.Summary))
		for _, c := range w.Checks {
			fmt.Fprintf(&b, "- ✅ **%s**: %s\n", c.Name, c.Detail)
		}
		switch {
		case pushed != "" && !strings.HasPrefix(pushed, "failed"):
			fmt.Fprintf(&b, "\nPushed as %s.\n", pushed)
		case pushed != "":
			fmt.Fprintf(&b, "\nCould not push (%s); apply it from the repository root with `git apply`:\n", strings.TrimPrefix(pushed, "failed: "))
		default:
			b.WriteString("\nApply it from the repository root with `git apply`:\n")
		}
		if pushed == "" || strings.HasPrefix(pushed, "failed") {
			fence := "```"
			for strings.Contains(w.Diff, fence) {
				fence += "`"
			}
			fmt.Fprintf(&b, "\n%sdiff\n%s%s\n", fence, w.Diff, fence)
		}
	} else {
		fmt.Fprintf(&b, "**Litmus fix · no verified patch** — %s (`%s`)\n\nEvery candidate failed verification, so Litmus is not proposing one:\n\n", f.Title, fp)
		for _, a := range res.Attempts {
			fmt.Fprintf(&b, "- %s (%s): %s\n", a.Source, orDash(a.Summary), orDash(a.Reason))
		}
	}
	if res.CostUSD > 0 {
		fmt.Fprintf(&b, "\n<sub>LLM cost: $%.4f · patches are verified by execution, not by the LLM</sub>\n", res.CostUSD)
	}
	return strings.TrimRight(b.String(), "\n")
}

func listFindings(fs []core.Finding) string {
	if len(fs) == 0 {
		return "Litmus finds nothing to fix on the current head."
	}
	var b strings.Builder
	b.WriteString("Which finding? Reply `@litmus fix` in a finding's thread, or comment `@litmus fix <id>` with one of:\n\n")
	for _, f := range fs {
		fmt.Fprintf(&b, "- `%s` · **%s** `%s:%d` %s\n", publisher.Fingerprint(f), f.Grade, f.File, f.StartLine, f.Title)
	}
	return strings.TrimRight(b.String(), "\n")
}

// pushCommit fast-forwards branch on remote to sha. It never forces: if the
// branch moved since the review, the push is rejected and nothing changes.
// The token is passed to git through its environment, never argv or config.
func pushCommit(ctx context.Context, dir, remote, sha, branch, token string) error {
	url, err := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "--push", remote).Output()
	if err != nil {
		return fmt.Errorf("remote %s: %w", remote, err)
	}
	extra := []string{"GIT_TERMINAL_PROMPT=0"}
	if token != "" && strings.HasPrefix(strings.TrimSpace(string(url)), "https://") {
		auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		extra = append(extra, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraheader",
			"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+auth)
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "-c", "core.hooksPath="+os.DevNull,
		"push", "--quiet", "--no-verify", remote, sha+":refs/heads/"+branch)
	cmd.Env = sandbox.BuildScrubbedEnv(nil, extra)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func capitalize(s string) string {
	if s == "" {
		return "Patch"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
