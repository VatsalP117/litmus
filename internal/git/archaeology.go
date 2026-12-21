package git

import (
	"context"
	"fmt"
	"strings"
)

// Blame runs `git blame` on a bounded line range of file inside repoRoot.
func Blame(ctx context.Context, repoRoot, file string, startLine, endLine int) (string, error) {
	if !IsGitRepoRoot(repoRoot) {
		return "(no git history available)", nil
	}
	if startLine < 1 {
		startLine = 1
	}
	if endLine < startLine {
		endLine = startLine
	}
	out, err := runGit(ctx, repoRoot, "blame", "-L", fmt.Sprintf("%d,%d", startLine, endLine), "--", file)
	if err != nil {
		return "", err
	}
	return out, nil
}

// Log returns recent commit summaries touching file.
func Log(ctx context.Context, repoRoot, file string, limit int) (string, error) {
	if !IsGitRepoRoot(repoRoot) {
		return "(no git history available)", nil
	}
	if limit <= 0 {
		limit = 5
	}
	args := []string{"log", fmt.Sprintf("-n%d", limit), "--oneline"}
	if file != "" {
		args = append(args, "--", file)
	}
	return runGit(ctx, repoRoot, args...)
}

// ResolveRef resolves a git ref (branch, tag, SHA) to its full commit hash.
func ResolveRef(ctx context.Context, repoRoot, ref string) (string, error) {
	out, err := runGit(ctx, repoRoot, "rev-parse", "--verify", ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// CurrentBranch returns the active branch name (or empty string on detached HEAD).
func CurrentBranch(ctx context.Context, repoRoot string) string {
	out, err := runGit(ctx, repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	b := strings.TrimSpace(out)
	if b == "HEAD" {
		return ""
	}
	return b
}

// BranchInfo describes a candidate branch/PR ref for open-PR collision analysis.
type BranchInfo struct {
	Name string
	SHA  string
}

// ListCandidateBranches lists local branches (and optional refs/pull/*/head refs) other than excludeRefs.
func ListCandidateBranches(ctx context.Context, repoRoot string, excludeRefs map[string]bool) ([]BranchInfo, error) {
	if !IsGitRepoRoot(repoRoot) {
		return nil, nil
	}
	out, err := runGit(ctx, repoRoot, "for-each-ref", "--format=%(refname:short) %(objectname)", "refs/heads/", "refs/pull/")
	if err != nil {
		return nil, err
	}
	var branches []BranchInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 2 {
			continue
		}
		name, sha := parts[0], parts[1]
		if excludeRefs[name] || excludeRefs[sha] {
			continue
		}
		branches = append(branches, BranchInfo{Name: name, SHA: sha})
	}
	return branches, nil
}

// ChangedFilesBetween returns paths modified between baseRef and targetRef.
func ChangedFilesBetween(ctx context.Context, repoRoot, baseRef, targetRef string) ([]string, error) {
	out, err := runGit(ctx, repoRoot, "diff", "--name-only", fmt.Sprintf("%s...%s", baseRef, targetRef))
	if err != nil {
		out, err = runGit(ctx, repoRoot, "diff", "--name-only", baseRef, targetRef)
		if err != nil {
			return nil, err
		}
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			files = append(files, line)
		}
	}
	return files, nil
}
