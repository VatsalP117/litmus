package github

import (
	"context"
	"fmt"
	"strings"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
)

// OpenPRSource lists the repository's other open PRs into the same base branch
// (an analyzer.PRSource). Each candidate's changed files are fetched so the
// openpr analyzer can prioritize overlapping PRs; heads are fetched lazily.
type OpenPRSource struct {
	Client  *Client
	Self    int    // the PR under review, excluded
	Base    string // base branch name, e.g. "main"
	RepoDir string // local clone (the reviewed directory)
	Remote  string // git remote to fetch PR heads from; default "origin"
	// Subdir is RepoDir relative to the repository root ("" at the root):
	// GitHub reports root-relative paths, the review uses RepoDir-relative ones.
	Subdir string
	// MaxCandidates bounds API calls (one files listing per candidate).
	MaxCandidates int
}

func (s *OpenPRSource) OpenPRs(ctx context.Context) ([]core.PullRequest, error) {
	limit := s.MaxCandidates
	if limit <= 0 {
		limit = 30
	}
	prs, err := s.Client.ListOpenPRs(ctx, s.Base, limit+1)
	if err != nil {
		return nil, err
	}
	var out []core.PullRequest
	for _, pr := range prs {
		if pr.Number == s.Self || len(out) == limit {
			continue
		}
		files, err := s.Client.PRFiles(ctx, pr.Number, 3000)
		if err != nil {
			return nil, fmt.Errorf("github: files of #%d: %w", pr.Number, err)
		}
		out = append(out, core.PullRequest{
			Number: pr.Number, Ref: pr.Head.Ref, Title: pr.Title, URL: pr.HTMLURL,
			HeadSHA: pr.Head.SHA, Files: relativeTo(files, s.Subdir),
		})
	}
	return out, nil
}

// Fetch brings the PR's head commit into the local object store without
// creating any local ref.
func (s *OpenPRSource) Fetch(ctx context.Context, pr core.PullRequest) error {
	if git.HasCommit(ctx, s.RepoDir, pr.HeadSHA) {
		return nil
	}
	remote := s.Remote
	if remote == "" {
		remote = "origin"
	}
	if err := git.FetchRef(ctx, s.RepoDir, remote, fmt.Sprintf("refs/pull/%d/head", pr.Number)); err != nil {
		return err
	}
	if !git.HasCommit(ctx, s.RepoDir, pr.HeadSHA) {
		return fmt.Errorf("github: head %s of #%d not found after fetch (pushed to since listing?)", pr.HeadSHA, pr.Number)
	}
	return nil
}

// relativeTo keeps paths under subdir, made relative to it.
func relativeTo(paths []string, subdir string) []string {
	subdir = strings.Trim(subdir, "/")
	if subdir == "" {
		return paths
	}
	var out []string
	for _, p := range paths {
		if rest, ok := strings.CutPrefix(p, subdir+"/"); ok {
			out = append(out, rest)
		}
	}
	return out
}
