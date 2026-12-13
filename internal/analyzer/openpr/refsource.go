package openpr

import (
	"context"
	"fmt"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
)

// RefSource treats local git refs (branches, tags, SHAs) as open PRs against
// Base. It backs `litmus check --open-prs` and offline evals.
type RefSource struct {
	RepoDir string
	Base    string
	Refs    []string
}

func (s RefSource) OpenPRs(ctx context.Context) ([]core.PullRequest, error) {
	out := make([]core.PullRequest, 0, len(s.Refs))
	for _, ref := range s.Refs {
		sha, err := git.RevParse(ctx, s.RepoDir, ref)
		if err != nil {
			return nil, err
		}
		files, err := git.ChangedFiles(ctx, s.RepoDir, s.Base, sha)
		if err != nil {
			return nil, fmt.Errorf("openpr: files changed by %s: %w", ref, err)
		}
		out = append(out, core.PullRequest{Ref: ref, HeadSHA: sha, Files: files})
	}
	return out, nil
}

// Fetch is a no-op: local refs are already in the object store.
func (s RefSource) Fetch(ctx context.Context, pr core.PullRequest) error {
	if !git.HasCommit(ctx, s.RepoDir, pr.HeadSHA) {
		return fmt.Errorf("openpr: commit %s for %s not found", pr.HeadSHA, pr.Label())
	}
	return nil
}
